package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDispatchAutonomyClassGatingForRolloutTargets(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()
	cfg.Gates.Mode = gateModeStrict
	cfg.Autonomy.Prod = []string{"*prod*"}
	cfg.Autonomy.Dev = []string{"dev*", "latest"}
	cfg.Autonomy.Max = 7

	cases := []struct {
		name      string
		beadJSON  string
		role      string
		level     int
		by        string
		wantAllow bool
		wantErr   string
	}{
		{
			name:      "dev target class 5 blocked at L4",
			beadJSON:  `[{"id":"roll-dev-4","title":"Rollout to dev","status":"open","labels":["role:rollout","rollout-target:dev"]}]`,
			level:     4,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 5",
		},
		{
			name:      "dev target class 5 allowed at L5",
			beadJSON:  `[{"id":"roll-dev-5","title":"Rollout to dev","status":"open","labels":["role:rollout","rollout-target:dev"]}]`,
			level:     5,
			by:        "coordinator",
			wantAllow: true,
		},
		{
			name:      "latest dev target class 5 allowed at L5",
			beadJSON:  `[{"id":"roll-latest-5","title":"Rollout to latest","status":"open","labels":["role:rollout","rollout-target:latest"]}]`,
			level:     5,
			by:        "coordinator",
			wantAllow: true,
		},
		{
			name:      "staging target class 6 blocked at L5",
			beadJSON:  `[{"id":"roll-stg-5","title":"Rollout to staging","status":"open","labels":["role:rollout","rollout-target:staging"]}]`,
			level:     5,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 6",
		},
		{
			name:      "staging target class 6 allowed at L6",
			beadJSON:  `[{"id":"roll-stg-6","title":"Rollout to staging","status":"open","labels":["role:rollout","rollout-target:staging"]}]`,
			level:     6,
			by:        "coordinator",
			wantAllow: true,
		},
		{
			name:      "prod target class 7 blocked at L6",
			beadJSON:  `[{"id":"roll-prod-6","title":"Rollout to prod","status":"open","labels":["role:rollout","rollout-target:prod"]}]`,
			level:     6,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 7",
		},
		{
			name:      "prod target class 7 allowed by TJ",
			beadJSON:  `[{"id":"roll-prod-tj","title":"Rollout to prod","status":"open","labels":["role:rollout","rollout-target:prod"]}]`,
			level:     4,
			by:        "TJ",
			wantAllow: true,
		},
		{
			name:      "untargeted rollout with next remains class 3 at L4",
			beadJSON:  `[{"id":"roll-plain-next","title":"Rollout check","status":"open","labels":["next","role:rollout"]}]`,
			level:     4,
			by:        "coordinator",
			wantAllow: true,
		},
		{
			name:      "untargeted rollout without next is class 5 blocked at L4",
			beadJSON:  `[{"id":"roll-plain-4","title":"Rollout check","status":"open","labels":["role:rollout"]}]`,
			level:     4,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 5",
		},
		{
			name:      "untargeted rollout without next is class 5 allowed at L5",
			beadJSON:  `[{"id":"roll-plain-5","title":"Rollout check","status":"open","labels":["role:rollout"]}]`,
			level:     5,
			by:        "coordinator",
			wantAllow: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "bd.log"))
			_ = os.Remove(filepath.Join(dir, "herdr.log"))
			c := cfg
			c.Autonomy.Level = tc.level
			t.Setenv("FAKE_BEAD", tc.beadJSON)
			var raw []Bead
			if err := json.Unmarshal([]byte(tc.beadJSON), &raw); err != nil {
				t.Fatal(err)
			}
			msg, err := dispatch(c, newHerdr(), raw[0].ID, DispatchOpts{Role: tc.role, By: tc.by})
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("expected dispatch allowed, got err=%v", err)
				}
				if !strings.Contains(msg, "role rollout") {
					t.Errorf("msg = %q, want role rollout", msg)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got err=%v msg=%q", tc.wantErr, err, msg)
			}
			if hasLine(logLines(t, dir, "bd"), "update "+raw[0].ID+" --claim") {
				t.Error("denied rollout dispatch should not claim bead")
			}
		})
	}
}

func TestDispatchAutonomyClassForSelectedVsUnselectedBeads(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()
	cfg.Gates.Mode = gateModeStrict
	cfg.Autonomy.Max = 7

	cases := []struct {
		name      string
		beadJSON  string
		level     int
		by        string
		wantAllow bool
		wantNote  string
		wantErr   string
	}{
		{
			name:      "unselected open bead blocked at L3 as class 5",
			beadJSON:  `[{"id":"unsel-3","title":"Backlog task","status":"open"}]`,
			level:     3,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 5",
		},
		{
			name:      "unselected open bead blocked at L4 as class 5",
			beadJSON:  `[{"id":"unsel-4","title":"Backlog task","status":"open"}]`,
			level:     4,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 5",
		},
		{
			name:      "unselected open bead allowed at L5 as class 5",
			beadJSON:  `[{"id":"unsel-5","title":"Backlog task","status":"open"}]`,
			level:     5,
			by:        "coordinator",
			wantAllow: true,
			wantNote:  "AUTO: [coordinator L5 C5]",
		},
		{
			name:      "unselected open bead allowed by operator at L2",
			beadJSON:  `[{"id":"unsel-op","title":"Backlog task","status":"open"}]`,
			level:     2,
			by:        "human",
			wantAllow: true,
		},
		{
			name:      "next bead blocked at L2 as class 3",
			beadJSON:  `[{"id":"next-2","title":"Selected task","status":"open","labels":["next"]}]`,
			level:     2,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 3",
		},
		{
			name:      "next bead allowed at L3 as class 3",
			beadJSON:  `[{"id":"next-3","title":"Selected task","status":"open","labels":["next"]}]`,
			level:     3,
			by:        "coordinator",
			wantAllow: true,
			wantNote:  "AUTO: [coordinator L3 C3]",
		},
		{
			name:      "schedule bead allowed at L3 as class 3",
			beadJSON:  `[{"id":"sched-3","title":"Daily distill","status":"open","labels":["schedule:daily-distill"]}]`,
			level:     3,
			by:        "coordinator",
			wantAllow: true,
			wantNote:  "AUTO: [coordinator L3 C3]",
		},
		{
			name:      "empty schedule label fails closed as class 5 at L4",
			beadJSON:  `[{"id":"sched-empty","title":"Malformed schedule","status":"open","labels":["schedule:"]}]`,
			level:     4,
			by:        "coordinator",
			wantAllow: false,
			wantErr:   "class 5",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "bd.log"))
			_ = os.Remove(filepath.Join(dir, "herdr.log"))
			c := cfg
			c.Autonomy.Level = tc.level
			t.Setenv("FAKE_BEAD", tc.beadJSON)
			var raw []Bead
			if err := json.Unmarshal([]byte(tc.beadJSON), &raw); err != nil {
				t.Fatal(err)
			}
			msg, err := dispatch(c, newHerdr(), raw[0].ID, DispatchOpts{By: tc.by})
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("expected dispatch allowed, got err=%v", err)
				}
				if tc.wantNote != "" && !hasLine(logLines(t, dir, "bd"), "note "+raw[0].ID+" "+tc.wantNote) {
					t.Errorf("bd log missing %q:\n%s", tc.wantNote, strings.Join(logLines(t, dir, "bd"), "\n"))
				}
				return
			}
			if !errors.Is(err, errNotAutonomous) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected errNotAutonomous containing %q, got err=%v msg=%q", tc.wantErr, err, msg)
			}
			if hasLine(logLines(t, dir, "bd"), "update "+raw[0].ID+" --claim") {
				t.Error("denied dispatch should not claim bead")
			}
		})
	}

	// Verify pi-rpc backend enforces the same Class 5 gate for unselected beads at L4.
	t.Run("pi-rpc unselected open bead blocked at L4 as class 5", func(t *testing.T) {
		shortState, err := os.MkdirTemp("", "qm-rpc-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(shortState) })
		t.Setenv("QUARTERMASTER_STATE_DIR", shortState)
		_ = os.Remove(filepath.Join(dir, "bd.log"))
		c := cfg
		c.Autonomy.Level = 4
		t.Setenv("FAKE_BEAD", `[{"id":"rpc-unsel-4","title":"Backlog RPC","status":"open"}]`)
		_, err = dispatch(c, newHerdr(), "rpc-unsel-4", DispatchOpts{Backend: rpcBackend, Kind: "pi", By: "coordinator"})
		if !errors.Is(err, errNotAutonomous) || !strings.Contains(err.Error(), "class 5") {
			t.Fatalf("expected pi-rpc unselected dispatch class 5 refusal at L4, got %v", err)
		}
	})
}

func TestDispatchWithRolloutTargetFlagAndIdempotency(t *testing.T) {
	dir := fakeRoleTools(t)
	// Extend fake bd to handle `create` returning JSON and `list` returning FAKE_BEADS_LIST.
	bdScript := `#!/bin/sh
echo "$*" >> "$LOG/bd.log"
case "$1" in
show) echo "$FAKE_BEAD" ;;
list) echo "${FAKE_BEADS_LIST:-[]}" ;;
create) echo '{"id":"roll-99","title":"Rollout Ship cache to dev","status":"open","labels":["role:rollout","rollout-target:dev"]}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(bdScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := hostsConfig()
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Prod = []string{"*prod*"}
	cfg.Autonomy.Dev = []string{"dev*", "latest"}

	// Fail closed if --rollout-target is invalid or combined with a non-implementer role.
	t.Setenv("FAKE_BEAD", `[{"id":"impl-1","title":"Ship cache","status":"open"}]`)
	if _, err := dispatch(cfg, newHerdr(), "impl-1", DispatchOpts{RolloutTarget: "bad target"}); err == nil || !strings.Contains(err.Error(), "invalid rollout target") {
		t.Fatalf("expected invalid rollout target error, got %v", err)
	}
	if _, err := dispatch(cfg, newHerdr(), "impl-1", DispatchOpts{Role: roleReviewer, RolloutTarget: "dev"}); err == nil || !strings.Contains(err.Error(), "implementer dispatches") {
		t.Fatalf("expected non-implementer --rollout-target error, got %v", err)
	}

	// Happy path: dispatch implementer with --rollout-target dev creates sibling rollout bead blocked on impl-1.
	t.Setenv("FAKE_BEAD", `[{"id":"impl-1","title":"Ship cache","status":"open","priority":2,"parent":"epic-7","labels":["repo:infra"]}]`)
	t.Setenv("FAKE_BEADS_LIST", `[]`)
	msg, err := dispatch(cfg, newHerdr(), "impl-1", DispatchOpts{RolloutTarget: "dev", By: "coordinator"})
	if err != nil {
		t.Fatalf("dispatch --rollout-target dev: %v", err)
	}
	if !strings.Contains(msg, "chained rollout bead roll-99 (target dev, class 5) blocked on impl-1") {
		t.Fatalf("dispatch msg missing chained rollout summary: %q", msg)
	}
	fullBDLog := strings.Join(logLines(t, dir, "bd"), "\n")
	if !strings.Contains(fullBDLog, "create Rollout Ship cache to dev") {
		t.Fatalf("expected bd create call in log:\n%s", fullBDLog)
	}
	for _, want := range []string{"--parent epic-7", "role:rollout,rollout-target:dev,repo:infra", "--deps blocked-by:impl-1"} {
		if !strings.Contains(fullBDLog, want) {
			t.Errorf("bd create log missing %q:\n%s", want, fullBDLog)
		}
	}
	if strings.Contains(fullBDLog, "--parent impl-1") {
		t.Errorf("rollout bead must not be parented under impl-1:\n%s", fullBDLog)
	}
}

func TestRolloutChainCLIIdempotentAndStatus(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Gates.Mode = gateModeStrict
	cfg.Autonomy.Level = 5
	cfg.Autonomy.Prod = []string{"*prod*"}
	cfg.Autonomy.Dev = []string{"dev*", "latest"}

	beads := []Bead{
		{ID: "impl-10", Title: "Add queue worker", Status: StatusInProgress, Priority: 1, Parent: "epic-2"},
	}
	var created []BeadCreateOpts
	var notes []string
	env := rolloutChainEnv{
		show: func(id string) (Bead, error) {
			for _, b := range beads {
				if b.ID == id {
					return b, nil
				}
			}
			return Bead{}, errBeadNotFound
		},
		nonClosed: func() ([]Bead, error) { return slices.Clone(beads), nil },
		createBead: func(opts BeadCreateOpts) (Bead, error) {
			created = append(created, opts)
			b := Bead{
				ID:           "roll-10",
				Title:        opts.Title,
				Status:       StatusOpen,
				Priority:     opts.Priority,
				Parent:       opts.Parent,
				Labels:       opts.Labels,
				Description:  opts.Description,
				Dependencies: []Dependency{{DependsOn: opts.BlockedBy[0], Type: "blocks"}},
			}
			beads = append(beads, b)
			return b, nil
		},
		note: func(id, text string) error {
			notes = append(notes, id+": "+text)
			return nil
		},
		enforce: func(b Bead, action, by string) (string, error) {
			return allow(b.ID, by, action, classHousekeeping, 5, "")
		},
	}

	// First chain creates roll-10.
	var buf bytes.Buffer
	if err := rolloutCmd(cfg, env, []string{"chain", "impl-10", "--target", "dev", "--json"}, &buf); err != nil {
		t.Fatalf("rollout chain: %v", err)
	}
	var res1 RolloutChainResult
	if err := json.Unmarshal(buf.Bytes(), &res1); err != nil {
		t.Fatalf("unmarshal chain JSON: %v", err)
	}
	if !res1.Created || res1.RolloutBead != "roll-10" || res1.TargetClass != 5 {
		t.Fatalf("unexpected first chain result: %+v", res1)
	}
	if len(created) != 1 || created[0].Parent != "epic-2" {
		t.Fatalf("unexpected created opts: %+v", created)
	}

	// Second chain for same (impl-10, dev) reuses roll-10 without creating a duplicate.
	buf.Reset()
	if err := rolloutCmd(cfg, env, []string{"chain", "impl-10", "--target", "dev", "--json"}, &buf); err != nil {
		t.Fatalf("second rollout chain: %v", err)
	}
	var res2 RolloutChainResult
	if err := json.Unmarshal(buf.Bytes(), &res2); err != nil {
		t.Fatalf("unmarshal second chain JSON: %v", err)
	}
	if res2.Created || res2.RolloutBead != "roll-10" || len(created) != 1 {
		t.Fatalf("second chain should reuse roll-10: res=%+v created=%d", res2, len(created))
	}

	// Status reports target class, level, auto_allowed, and blocker.
	buf.Reset()
	if err := rolloutCmd(cfg, env, []string{"status", "impl-10", "--json"}, &buf); err != nil {
		t.Fatalf("rollout status --json: %v", err)
	}
	var rows []rolloutChainStatusRow
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("unexpected rollout status JSON: %v\n%s", err, buf.String())
	}
	if rows[0].Bead != "roll-10" || rows[0].Target != "dev" || rows[0].TargetClass != 5 || !rows[0].AutoAllowed || !slices.Equal(rows[0].BlockedBy, []string{"impl-10"}) {
		t.Fatalf("unexpected status row: %+v", rows[0])
	}

	// liveRolloutChainEnv enforces Class 3 bead creation even when impl lacks next at L4.
	cfgL4 := cfg
	cfgL4.Autonomy.Level = 4
	liveEnv := liveRolloutChainEnv(cfgL4)
	if prefix, err := liveEnv.enforce(Bead{ID: "impl-10", Status: StatusInProgress}, "dispatch", "coordinator"); err != nil || prefix != "AUTO: [coordinator L4 C3]" {
		t.Fatalf("liveRolloutChainEnv enforce at L4 = %q, %v; want AUTO: [coordinator L4 C3]", prefix, err)
	}
}

func TestDispatchResourceLockBlocksConcurrentAndAllowsForceOrRelease(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()
	cfg.Autonomy.Level = 5

	// 1. Blocked while holder-1 (in_progress) holds lock:staging-cluster (even with --by TJ).
	t.Setenv("FAKE_BEAD", `[{"id":"task-2","title":"Deploy staging schema","status":"open","labels":["lock:staging-cluster"]}]`)
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"holder-1","title":"Run staging upgrade","status":"in_progress","labels":["lock:staging-cluster"]}]`)
	_, err := dispatch(cfg, newHerdr(), "task-2", DispatchOpts{By: "TJ"})
	if !errors.Is(err, errResourceLocked) {
		t.Fatalf("expected errResourceLocked, got %v", err)
	}
	for _, want := range []string{"task-2", "lock:staging-cluster", "holder-1", "--force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	if hasLine(logLines(t, dir, "bd"), "update task-2 --claim") {
		t.Error("locked dispatch must not claim bead")
	}
	if hasLine(logLines(t, dir, "herdr"), "worktree create") || hasLine(logLines(t, dir, "herdr"), "agent start") {
		t.Error("locked dispatch must not create worktree or start agent")
	}

	// 2. Native pi-rpc backend also fails closed on held lock:staging-cluster.
	_, err = dispatch(cfg, newHerdr(), "task-2", DispatchOpts{Backend: rpcBackend, Kind: "pi", By: "TJ"})
	if !errors.Is(err, errResourceLocked) || !strings.Contains(err.Error(), "holder-1") {
		t.Fatalf("pi-rpc locked dispatch expected errResourceLocked naming holder-1, got %v", err)
	}

	// 3. Malformed lock: label fails closed even with --force.
	t.Setenv("FAKE_BEAD", `[{"id":"task-bad","title":"Bad lock","status":"open","labels":["lock:"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "task-bad", DispatchOpts{Force: true, By: "TJ"}); err == nil || !strings.Contains(err.Error(), "empty lock:") {
		t.Fatalf("malformed lock with --force should fail closed, got %v", err)
	}

	// 4. --force overrides a held lock and dispatches cleanly.
	_ = os.Remove(filepath.Join(dir, "bd.log"))
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	t.Setenv("FAKE_BEAD", `[{"id":"task-2","title":"Deploy staging schema","status":"open","labels":["lock:staging-cluster"]}]`)
	if _, err := dispatch(cfg, newHerdr(), "task-2", DispatchOpts{Force: true, By: "coordinator"}); err != nil {
		t.Fatalf("dispatch --force should override held lock: %v", err)
	}
	if !hasLine(logLines(t, dir, "bd"), "update task-2 --claim") {
		t.Error("forced dispatch should claim bead")
	}

	// 5. Once holder-1 closes (or removes the lock label), dispatch succeeds without --force.
	_ = os.Remove(filepath.Join(dir, "bd.log"))
	_ = os.Remove(filepath.Join(dir, "herdr.log"))
	t.Setenv("FAKE_BEADS_LIST", `[{"id":"holder-1","title":"Run staging upgrade","status":"closed","labels":["lock:staging-cluster"]},{"id":"holder-2","title":"No longer locked","status":"in_progress","labels":[]}]`)
	if _, err := dispatch(cfg, newHerdr(), "task-2", DispatchOpts{By: "coordinator"}); err != nil {
		t.Fatalf("dispatch after lock release failed: %v", err)
	}
}

// delegatedHarness is a fake herdr listing agents (a JSON array whose
// "$HOME_DIR" and "$DESK_DIR" stand for the coordinator home and the desk
// directory), and a ticker that already runs, so openDeskSession and
// openCoordinator neither spawn anything nor start a ticker. ensureCoordinatorExec is stubbed to
// count its calls and return execErr.
func delegatedHarness(t *testing.T, cfg Config, agents string, execErr error) (bin, calls string, execStarts *int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		pidPath():    strconv.Itoa(os.Getpid()),
		socketFile(): cfg.coordSocket(),
		nameFile():   tickerName,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	agents = strings.NewReplacer("$HOME_DIR", coordinatorHome(), "$DESK_DIR", cfg.deskDir()).Replace(agents)
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "herdr")
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$1 $2" in
"agent list") echo '{"result":{"agents":` + agents + `}}' ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
"workspace get") echo '{"result":{"workspace":{"label":"quartermaster"}}}' ;;
*) echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	n := 0
	execStarts = &n
	old := ensureCoordinatorExec
	t.Cleanup(func() { ensureCoordinatorExec = old })
	ensureCoordinatorExec = func(Config) (coordinatorExecStatus, error) {
		n++
		if execErr != nil {
			return coordinatorExecStatus{}, execErr
		}
		return coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 4242}, nil
	}
	withHandoffLookup(t, "")
	return bin, calls, execStarts
}

func delegatedTestConfig(agent string) Config {
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: agent, CoordinatorMode: coordinatorModeDelegated}
	cfg.DelegatedConfig.DeskAgent = "claude"
	return cfg
}

func herdrCalls(t *testing.T, calls string) string {
	t.Helper()
	b, err := os.ReadFile(calls)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// Delegated mode over pi-rpc: Layer 2 (quartermaster-exec) is made alive
// first, then the desk session starts in the desk directory with its own
// guide, QUARTERMASTER_LAYER=desk and the desk's first prompt.
func TestOpenDeskSessionStartsLayer2ThenDesk(t *testing.T) {
	cfg := delegatedTestConfig("pi")
	bin, calls, starts := delegatedHarness(t, cfg, `[]`, nil)
	msg, err := openDeskSession(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	if *starts != 1 {
		t.Fatalf("quartermaster-exec ensured %d times, want 1", *starts)
	}
	want := "agent list\n" +
		"workspace create --cwd " + cfg.deskDir() + " --label quartermaster-desk --focus\n" +
		"pane run w5:p1 export BEADS_ACTOR='claude' QUARTERMASTER_LAYER='desk'\n" +
		"agent start quartermaster-desk --kind claude --pane w5:p1 --timeout 30000\n" +
		"agent prompt quartermaster-desk " + deskFirstPrompt + "\n"
	if got := herdrCalls(t, calls); got != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(msg, "started the desk session in w5:p1") || !strings.Contains(msg, "Layer 2: quartermaster-exec idle (pi-rpc, pid 4242)") {
		t.Errorf("message %q", msg)
	}
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		b, err := os.ReadFile(filepath.Join(cfg.deskDir(), f))
		if err != nil || string(b) != deskGuide(cfg) {
			t.Errorf("%s = %.80q, %v; want deskGuide", f, b, err)
		}
	}
	// quartermaster-exec's pi starts in the coordinator home: it gets the
	// coordinator guide with its Layer 2 section, not the desk's.
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		b, err := os.ReadFile(filepath.Join(coordinatorHome(), f))
		if err != nil || string(b) != coordinatorGuide(cfg) || !strings.Contains(string(b), "## Delegated mode: you are Layer 2") {
			t.Errorf("coordinator home %s = %.80q, %v; want coordinatorGuide with the Layer 2 section", f, b, err)
		}
	}
}

// A coordinator home left by direct mode holds a guide without the Layer 2
// section; starting Layer 2 over pi-rpc replaces it before pi starts.
func TestOpenDeskSessionRefreshesStaleLayer2Guide(t *testing.T) {
	cfg := delegatedTestConfig("pi")
	bin, _, _ := delegatedHarness(t, cfg, `[]`, nil)
	direct := cfg
	direct.CoordinatorMode = ""
	if err := ensureCoordinatorDir(direct, coordinatorHome()); err != nil {
		t.Fatal(err)
	}
	var guideAtStart string
	old := ensureCoordinatorExec
	t.Cleanup(func() { ensureCoordinatorExec = old })
	ensureCoordinatorExec = func(Config) (coordinatorExecStatus, error) {
		b, _ := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md"))
		guideAtStart = string(b)
		return coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 1}, nil
	}
	if _, err := openDeskSession(cfg, Herdr{bin: bin}, ""); err != nil {
		t.Fatal(err)
	}
	if guideAtStart != coordinatorGuide(cfg) || strings.Contains(coordinatorGuide(direct), "Layer 2") {
		t.Fatalf("guide when quartermaster-exec started = %.120q", guideAtStart)
	}
}

// A herdr-backed Layer 2 keeps coordinator_name, starts unfocused in the
// coordinator home with QUARTERMASTER_LAYER=exec and the coordinator guide,
// and the desk session opens after it.
func TestOpenDeskSessionStartsHerdrLayer2Unfocused(t *testing.T) {
	cfg := delegatedTestConfig("claude")
	bin, calls, starts := delegatedHarness(t, cfg, `[]`, nil)
	msg, err := openDeskSession(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	if *starts != 0 {
		t.Fatal("a herdr Layer 2 started quartermaster-exec")
	}
	want := "agent list\n" +
		"workspace create --cwd " + coordinatorHome() + " --label quartermaster --no-focus\n" +
		"pane run w5:p1 export BEADS_ACTOR='claude' QUARTERMASTER_LAYER='exec'\n" +
		"agent start quartermaster --kind claude --pane w5:p1 --timeout 30000\n" +
		"agent prompt quartermaster " + layer2FirstPrompt + "\n" +
		"workspace create --cwd " + cfg.deskDir() + " --label quartermaster-desk --focus\n" +
		"pane run w5:p1 export BEADS_ACTOR='claude' QUARTERMASTER_LAYER='desk'\n" +
		"agent start quartermaster-desk --kind claude --pane w5:p1 --timeout 30000\n" +
		"agent prompt quartermaster-desk " + deskFirstPrompt + "\n"
	if got := herdrCalls(t, calls); got != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || string(b) != coordinatorGuide(cfg) || !strings.Contains(string(b), "you are Layer 2") {
		t.Errorf("Layer 2 guide = %.80q, %v", b, err)
	}
	if !strings.Contains(msg, "Layer 2: quartermaster started in w5:p1") {
		t.Errorf("message %q", msg)
	}
}

// With both layers running in their own directories, the desk session is
// focused and Layer 2 is left where it is.
func TestOpenDeskSessionFocusesDeskOnly(t *testing.T) {
	cfg := delegatedTestConfig("claude")
	bin, calls, _ := delegatedHarness(t, cfg, `[{"name":"quartermaster","pane_id":"w1:p1","workspace_id":"w1","cwd":"$HOME_DIR"},{"name":"quartermaster-desk","pane_id":"w2:p1","workspace_id":"w2","cwd":"$DESK_DIR"}]`, nil)
	msg, err := openDeskSession(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := herdrCalls(t, calls), "agent list\nagent focus quartermaster-desk\n"; got != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	if msg != "focused the desk session; Layer 2: quartermaster running in w1:p1" {
		t.Errorf("message %q", msg)
	}
	// An --agent the running desk session isn't is said not to apply.
	bin, _, _ = delegatedHarness(t, cfg, `[{"name":"quartermaster","pane_id":"w1:p1","workspace_id":"w1","cwd":"$HOME_DIR"},{"name":"quartermaster-desk","agent":"claude","pane_id":"w2:p1","workspace_id":"w2","cwd":"$DESK_DIR"}]`, nil)
	msg, err = openDeskSession(cfg, Herdr{bin: bin}, "pi")
	if err != nil || msg != "focused the desk session; it was already running as claude, so --agent pi did not apply (exit it first to start it as pi); Layer 2: quartermaster running in w1:p1" {
		t.Errorf("--agent pi: message %q, %v", msg, err)
	}
}

// Agents that hold a layer's name but run somewhere else are refused before
// anything starts or is focused: a direct-mode coordinator left running
// when Layer 2 is quartermaster-exec, a desk-named agent outside the desk
// directory, a herdr Layer 2 outside the coordinator home.
func TestOpenDeskSessionGuardsLayerIdentity(t *testing.T) {
	for name, tc := range map[string]struct {
		agent, agents, want string
	}{
		"direct coordinator under pi-rpc": {"pi", `[{"name":"quartermaster","pane_id":"w1:p1","cwd":"$HOME_DIR"}]`, "quartermaster coordinator --direct"},
		"desk name elsewhere":             {"pi", `[{"name":"quartermaster-desk","pane_id":"w2:p1","cwd":"/somewhere/else"}]`, "not the desk session's directory"},
		"herdr Layer 2 elsewhere":         {"claude", `[{"name":"quartermaster","pane_id":"w1:p1","cwd":"$DESK_DIR"}]`, "can't be Layer 2"},
		"legacy coordinator":              {"pi", `[{"name":"kelpie","pane_id":"w1:p1","cwd":"$HOME_DIR"}]`, "still named kelpie"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := delegatedTestConfig(tc.agent)
			bin, calls, starts := delegatedHarness(t, cfg, tc.agents, nil)
			_, err := openDeskSession(cfg, Herdr{bin: bin}, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := herdrCalls(t, calls); got != "agent list\n" {
				t.Errorf("herdr calls after a refusal:\n%s", got)
			}
			if *starts != 0 {
				t.Error("quartermaster-exec started despite the refusal")
			}
		})
	}
}

// A Layer 2 that won't start still leaves the desk session open, and the
// command fails loudly naming Layer 2.
func TestOpenDeskSessionReportsLayer2Failure(t *testing.T) {
	cfg := delegatedTestConfig("pi")
	bin, calls, _ := delegatedHarness(t, cfg, `[]`, errors.New("no credentials"))
	_, err := openDeskSession(cfg, Herdr{bin: bin}, "")
	if err == nil || !strings.Contains(err.Error(), "Layer 2 (quartermaster-exec) is not running: no credentials") || !strings.Contains(err.Error(), "started the desk session") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(herdrCalls(t, calls), "agent start quartermaster-desk") {
		t.Error("the desk session did not open")
	}
}

// `quartermaster desk` in direct mode fails closed before it lists, starts
// or focuses anything, naming the setting it needs.
func TestOpenDeskSessionDirectModeFailsClosed(t *testing.T) {
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "pi"}
	bin, calls, starts := delegatedHarness(t, cfg, `[]`, nil)
	msg, err := openDeskSession(cfg, Herdr{bin: bin}, "")
	if err == nil || !strings.Contains(err.Error(), `coordinator_mode = "delegated"`) || !strings.Contains(err.Error(), `it is "direct"`) || msg != "" {
		t.Fatalf("msg %q, err = %v", msg, err)
	}
	if got := herdrCalls(t, calls); got != "" {
		t.Errorf("herdr calls in direct mode:\n%s", got)
	}
	if *starts != 0 {
		t.Error("quartermaster-exec started in direct mode")
	}
	if _, err := os.Stat(cfg.deskDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("direct mode created the desk directory: %v", err)
	}
}

// `quartermaster coordinator` in delegated mode over pi-rpc makes
// quartermaster-exec alive and shows it; it neither starts nor focuses the
// desk session, even when one runs.
func TestOpenCoordinatorDelegatedOpensLayer2NotDesk(t *testing.T) {
	cfg := delegatedTestConfig("pi")
	for name, agents := range map[string]string{
		"no desk":      `[]`,
		"desk running": `[{"name":"quartermaster-desk","pane_id":"w2:p1","workspace_id":"w2","cwd":"$DESK_DIR"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			bin, calls, starts := delegatedHarness(t, cfg, agents, nil)
			msg, err := openCoordinator(cfg, Herdr{bin: bin}, "")
			if err != nil {
				t.Fatal(err)
			}
			if *starts != 1 {
				t.Fatalf("quartermaster-exec ensured %d times, want 1", *starts)
			}
			if got := herdrCalls(t, calls); got != "agent list\n" {
				t.Fatalf("herdr calls:\n%s\nwant only the listing", got)
			}
			if !strings.HasPrefix(msg, "Layer 2: quartermaster-exec") || strings.Contains(msg, "desk") {
				t.Errorf("message %q", msg)
			}
			if _, err := os.Stat(cfg.deskDir()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("coordinator touched the desk directory: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || string(b) != coordinatorGuide(cfg) {
				t.Errorf("coordinator home guide = %.80q, %v", b, err)
			}
		})
	}
}

// `quartermaster coordinator` in delegated mode with a herdr Layer 2 starts
// it focused in the coordinator home when it is down, focuses it when it
// runs, and never starts or focuses the desk session.
func TestOpenCoordinatorDelegatedHerdrLayer2(t *testing.T) {
	cfg := delegatedTestConfig("claude")
	bin, calls, starts := delegatedHarness(t, cfg, `[]`, nil)
	msg, err := openCoordinator(cfg, Herdr{bin: bin}, "codex")
	if err != nil {
		t.Fatal(err)
	}
	want := "agent list\n" +
		"workspace create --cwd " + coordinatorHome() + " --label quartermaster --focus\n" +
		"pane run w5:p1 export BEADS_ACTOR='codex' QUARTERMASTER_LAYER='exec'\n" +
		"agent start quartermaster --kind codex --pane w5:p1 --timeout 30000\n" +
		"agent prompt quartermaster " + layer2FirstPrompt + "\n"
	if got := herdrCalls(t, calls); got != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	if msg != "started Layer 2 (quartermaster) in w5:p1" || *starts != 0 {
		t.Errorf("message %q, quartermaster-exec starts %d", msg, *starts)
	}

	bin, calls, _ = delegatedHarness(t, cfg, `[{"name":"quartermaster","pane_id":"w1:p1","workspace_id":"w1","cwd":"$HOME_DIR"},{"name":"quartermaster-desk","pane_id":"w2:p1","workspace_id":"w2","cwd":"$DESK_DIR"}]`, nil)
	msg, err = openCoordinator(cfg, Herdr{bin: bin}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := herdrCalls(t, calls), "agent list\nagent focus quartermaster\n"; got != want {
		t.Fatalf("herdr calls:\n%s\nwant:\n%s", got, want)
	}
	if msg != "focused Layer 2 (quartermaster)" {
		t.Errorf("message %q", msg)
	}
}

// `quartermaster coordinator` in delegated mode refuses an agent that holds
// Layer 2's name but is not Layer 2, and an agent kind Layer 2 can't be,
// before anything starts or is focused.
func TestOpenCoordinatorDelegatedGuardsLayer2(t *testing.T) {
	for name, tc := range map[string]struct {
		agent, kind, agents, want string
	}{
		"direct coordinator under pi-rpc": {"pi", "", `[{"name":"quartermaster","pane_id":"w1:p1","cwd":"$HOME_DIR"}]`, "quartermaster coordinator --direct"},
		"herdr Layer 2 elsewhere":         {"claude", "", `[{"name":"quartermaster","pane_id":"w1:p1","cwd":"$DESK_DIR"}]`, "can't be Layer 2"},
		"legacy coordinator":              {"pi", "", `[{"name":"kelpie","pane_id":"w1:p1","cwd":"$HOME_DIR"}]`, "still named kelpie"},
		"non-pi kind under pi-rpc":        {"pi", "claude", `[]`, "always pi"},
		"unknown kind":                    {"claude", "bogus", `[]`, "unknown agent kind"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := delegatedTestConfig(tc.agent)
			bin, calls, starts := delegatedHarness(t, cfg, tc.agents, nil)
			_, err := openCoordinator(cfg, Herdr{bin: bin}, tc.kind)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := herdrCalls(t, calls); got != "" && got != "agent list\n" {
				t.Errorf("herdr calls after a refusal:\n%s", got)
			}
			if *starts != 0 {
				t.Error("quartermaster-exec started despite the refusal")
			}
		})
	}
}

// Direct mode leaves the start byte-identical, retires the decisions a
// delegated run left in the desk inbox (and the router's memory) without
// waking anyone, and keeps delegation results for acknowledgement.
func TestOpenCoordinatorDirectRetiresStaleDeskDecisions(t *testing.T) {
	cfg, bin, calls := startCoordinatorHarness(t, "")
	withHandoffLookup(t, "")
	decision, err := writeDeskEvent(DeskEvent{Kind: DeskDecisionNeeded, Bead: "task-one", Key: "needs_me|task-one|fp", Question: "RUN: make deploy", At: t0})
	if err != nil {
		t.Fatal(err)
	}
	result, err := writeDeskEvent(DeskEvent{Kind: DeskDelegationDone, DelegationID: "dlg-0123456789ab", Summary: "shipped", At: t0.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := (deskEscalations{Version: 2, Seen: map[string]time.Time{"needs_me|task-one|fp": t0}, Routed: map[string]string{"needs_me|task-one|fp": decision}}).save(); err != nil {
		t.Fatal(err)
	}
	if _, err := openCoordinator(cfg, Herdr{bin: bin}, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := herdrCalls(t, calls), startCalls(coordinatorFirstPrompt); got != want {
		t.Fatalf("herdr calls:\n%s\nwant (unchanged direct start):\n%s", got, want)
	}
	left, _ := readDeskEvents()
	if len(left) != 1 || left[0].File != result {
		t.Fatalf("pending desk events = %+v; want only the delegation result", left)
	}
	if _, err := os.Stat(filepath.Join(deskEventsDoneDir(), decision)); err != nil {
		t.Errorf("decision not archived: %v", err)
	}
	if _, err := os.Stat(deskEscalationsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("router memory kept: %v", err)
	}
}

// Direct mode with no desk state creates none.
func TestOpenCoordinatorDirectLeavesNoDeskState(t *testing.T) {
	cfg, bin, _ := startCoordinatorHarness(t, "")
	withHandoffLookup(t, "")
	if _, err := openCoordinator(cfg, Herdr{bin: bin}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(deskStateDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct mode created %s: %v", deskStateDir(), err)
	}
}

// An agent named for the coordinator but running in the desk directory is a
// desk session: direct mode refuses to focus it as the coordinator.
func TestOpenCoordinatorDirectRefusesDeskSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	cfg := Config{CoordinatorName: "quartermaster", CoordinatorAgent: "claude"}
	bin, calls := fakeHerdrBin(t, dir, `[{"name":"quartermaster","pane_id":"w1:p1","workspace_id":"w1","cwd":"`+cfg.deskDir()+`"}]`, "quartermaster")
	_, err := openCoordinator(cfg, Herdr{bin: bin}, "")
	if err == nil || !strings.Contains(err.Error(), "it is a desk session") {
		t.Fatalf("err = %v", err)
	}
	if got := herdrCalls(t, calls); got != "agent list\n" {
		t.Errorf("herdr calls:\n%s", got)
	}
}

func TestDispatchAndCoordinatorActionableCLIErrors(t *testing.T) {
	if _, err := dispatch(Config{}, Herdr{}, "b-1", DispatchOpts{Backend: "bogus"}); err == nil || !strings.Contains(err.Error(), "want herdr or pi-rpc") {
		t.Errorf("unknown backend err = %v, want actionable hint", err)
	}
	if err := coordinatorSubCmd(Config{}, coordinatorCLIEnv{}, []string{"bogus"}, io.Discard); err == nil || !strings.Contains(err.Error(), "want status, ask, reply, restart or metrics") {
		t.Errorf("unknown coordinator command err = %v, want actionable hint", err)
	}
}

func TestBriefSingleWorkerDiagnosisToFixGuidance(t *testing.T) {
	b := Bead{ID: "task-77", Title: "Diagnose and fix flaky retry", Status: StatusInProgress}
	for name, useGitHub := range map[string]bool{"github": true, "forge-agnostic": false} {
		got := briefWithForge(b, "alice/task-77-retry", "/wt/task-77", "", "", useGitHub)
		for _, want := range []string{
			"Own diagnosis, implementation, and verification end-to-end in this worker",
			"avoid unnecessary investigator handoffs",
			"## Acceptance",
			"read-only verifier",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s brief missing %q:\n%s", name, want, got)
			}
		}
	}
}

func TestDispatchCalibratedRoleEffortWiring(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)

	cases := []struct {
		name      string
		kind      string
		role      string
		rolesCfg  map[string]RoleConfig
		wantFlag  string
		forbidStr string
	}{
		{
			name:     "claude reviewer calibrated high",
			kind:     "claude",
			role:     roleReviewer,
			wantFlag: "--effort high",
		},
		{
			name:     "pi investigator calibrated medium",
			kind:     "pi",
			role:     roleInvestigator,
			wantFlag: "--thinking medium",
		},
		{
			name:     "codex rollout calibrated low",
			kind:     "codex",
			role:     roleRollout,
			wantFlag: "--config model_reasoning_effort=low",
		},
		{
			name:      "claude implementer leaves effort unset by default",
			kind:      "claude",
			role:      roleImplementer,
			forbidStr: "--effort",
		},
		{
			name:      "claude rollout inherit clears calibrated low",
			kind:      "claude",
			role:      roleRollout,
			rolesCfg:  map[string]RoleConfig{roleRollout: {Effort: effortInherit}},
			forbidStr: "--effort",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "herdr.log"))
			_ = os.Remove(filepath.Join(dir, "bd.log"))
			cfg := hostsConfig()
			cfg.WorkerAgent = tc.kind
			cfg.Roles = tc.rolesCfg
			beadID := "eff-" + strconv.Itoa(i+1)
			t.Setenv("FAKE_BEAD", `[{"id":"`+beadID+`","title":"Calibrated effort test","status":"open","labels":["next"]}]`)
			if _, err := dispatch(cfg, newHerdr(), beadID, DispatchOpts{Role: tc.role}); err != nil {
				t.Fatalf("dispatch(%s, %s): %v", tc.kind, tc.role, err)
			}
			var startLine string
			for _, l := range logLines(t, dir, "herdr") {
				if strings.HasPrefix(l, "agent start "+beadID+" ") {
					startLine = l
					break
				}
			}
			if startLine == "" {
				t.Fatalf("missing agent start line in herdr.log:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
			}
			if tc.wantFlag != "" && !strings.Contains(startLine, tc.wantFlag) {
				t.Errorf("agent start = %q, want %q", startLine, tc.wantFlag)
			}
			if tc.forbidStr != "" && strings.Contains(startLine, tc.forbidStr) {
				t.Errorf("agent start = %q, unexpectedly contains %q", startLine, tc.forbidStr)
			}
		})
	}
}

func TestCoordinatorAndDeskEffortLaunchWiring(t *testing.T) {
	t.Run("direct coordinator passes coordinator_effort", func(t *testing.T) {
		cfg, bin, calls := startCoordinatorHarness(t, "")
		cfg.Agents = map[string]AgentConfig{
			"claude": {CoordinatorEffort: effortHigh},
		}
		withHandoffLookup(t, "")
		if _, err := openCoordinator(cfg, Herdr{bin: bin}, ""); err != nil {
			t.Fatalf("openCoordinator: %v", err)
		}
		got := herdrCalls(t, calls)
		if !strings.Contains(got, "agent start quartermaster --kind claude --pane w5:p1 --timeout 30000 -- --effort high\n") {
			t.Fatalf("direct coordinator did not wire --effort high:\n%s", got)
		}
	})

	t.Run("delegated desk passes desk_effort and herdr Layer 2 passes coordinator_effort", func(t *testing.T) {
		cfg := delegatedTestConfig("claude")
		cfg.Agents = map[string]AgentConfig{
			"claude": {CoordinatorEffort: effortHigh},
		}
		cfg.DelegatedConfig.DeskEffort = effortLow
		bin, calls, _ := delegatedHarness(t, cfg, `[]`, nil)
		if _, err := openDeskSession(cfg, Herdr{bin: bin}, ""); err != nil {
			t.Fatalf("openDeskSession: %v", err)
		}
		got := herdrCalls(t, calls)
		if !strings.Contains(got, "agent start quartermaster --kind claude --pane w5:p1 --timeout 30000 -- --effort high\n") {
			t.Errorf("herdr Layer 2 did not wire --effort high:\n%s", got)
		}
		if !strings.Contains(got, "agent start quartermaster-desk --kind claude --pane w5:p1 --timeout 30000 -- --effort low\n") {
			t.Errorf("desk session did not wire --effort low:\n%s", got)
		}
	})

	t.Run("desk_effort inherit clears coordinator_effort", func(t *testing.T) {
		cfg := delegatedTestConfig("pi")
		cfg.Agents = map[string]AgentConfig{
			"claude": {CoordinatorEffort: effortHigh},
		}
		cfg.DelegatedConfig.DeskEffort = effortInherit
		bin, calls, _ := delegatedHarness(t, cfg, `[]`, nil)
		if _, err := openDeskSession(cfg, Herdr{bin: bin}, ""); err != nil {
			t.Fatalf("openDeskSession: %v", err)
		}
		got := herdrCalls(t, calls)
		if !strings.Contains(got, "agent start quartermaster-desk --kind claude --pane w5:p1 --timeout 30000\n") {
			t.Fatalf("desk session did not clear coordinator effort via inherit:\n%s", got)
		}
	})

	t.Run("openDesk fails closed before starting Layer 2 when --agent pi conflicts with invalid desk_effort", func(t *testing.T) {
		cfg := delegatedTestConfig("pi")
		cfg.DelegatedConfig.DeskEffort = "turbo"
		bin, _, starts := delegatedHarness(t, cfg, `[]`, nil)
		if _, err := openDeskSession(cfg, Herdr{bin: bin}, "pi"); err == nil || !strings.Contains(err.Error(), "invalid pi desk_effort level") {
			t.Fatalf("openDeskSession(--agent pi) err = %v, want invalid pi desk_effort level", err)
		}
		if *starts != 0 {
			t.Fatalf("openDeskSession started Layer 2 %d times before failing desk effort validation, want 0", *starts)
		}
	})
}

func TestDispatchImplicitPiRPCFallbackAndReservations(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))

	cfg := hostsConfig()
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "claude" // default pi-rpc ignores worker_agent for plain pi/implementer dispatches
	cfg.Roles = map[string]RoleConfig{
		"browser": {Agent: "claude"},
	}

	t.Run("implicit worker_backend=pi-rpc routes explicit non-pi --agent to herdr", func(t *testing.T) {
		for _, kind := range []string{"claude", "codex", "muse", "agy"} {
			_ = os.Remove(filepath.Join(dir, "herdr.log"))
			id := "fb-" + kind
			t.Setenv("FAKE_BEAD", `[{"id":"`+id+`","title":"Non-pi agent","status":"open","labels":["next"]}]`)
			msg, err := dispatch(cfg, newHerdr(), id, DispatchOpts{Kind: kind, By: cfg.operatorName()})
			if err != nil {
				t.Fatalf("dispatch(--agent %s): %v", kind, err)
			}
			if !strings.Contains(msg, "started "+kind+" on "+id) {
				t.Errorf("msg = %q, want started %s on %s", msg, kind, id)
			}
			if rpcExists(id) {
				t.Errorf("%s unexpectedly created pi-rpc reservation", id)
			}
			if !hasLine(logLines(t, dir, "herdr"), "agent start "+id+" --kind "+kind) {
				t.Errorf("herdr.log missing agent start for %s:\n%s", kind, strings.Join(logLines(t, dir, "herdr"), "\n"))
			}
		}
	})

	t.Run("implicit worker_backend=pi-rpc routes explicit --role browser to herdr", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_BEAD", `[{"id":"fb-role1","title":"Browser role","status":"open","labels":["next"]}]`)
		msg, err := dispatch(cfg, newHerdr(), "fb-role1", DispatchOpts{Role: "browser", By: cfg.operatorName()})
		if err != nil {
			t.Fatalf("dispatch(--role browser): %v", err)
		}
		if !strings.Contains(msg, "started claude on fb-role1") {
			t.Fatalf("msg = %q, want started claude on fb-role1", msg)
		}
		if rpcExists("fb-role1") {
			t.Fatal("browser role unexpectedly created pi-rpc reservation")
		}
	})

	t.Run("implicit worker_backend=pi-rpc routes bead role:browser label to herdr", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_BEAD", `[{"id":"fb-role2","title":"Browser label","status":"open","labels":["next","role:browser"]}]`)
		msg, err := dispatch(cfg, newHerdr(), "fb-role2", DispatchOpts{By: cfg.operatorName()})
		if err != nil {
			t.Fatalf("dispatch(role:browser): %v", err)
		}
		if !strings.Contains(msg, "started claude on fb-role2") {
			t.Fatalf("msg = %q, want started claude on fb-role2", msg)
		}
		if rpcExists("fb-role2") {
			t.Fatal("role:browser bead unexpectedly created pi-rpc reservation")
		}
	})

	t.Run("implicit worker_backend=pi-rpc still protects existing pi-rpc reservation on fallback", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		if err := writeTestJSON(filepath.Join(rpcDir("fb-res"), "worker.json"), rpcWorker{Bead: "fb-res", Cwd: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_BEAD", `[{"id":"fb-res","title":"Reserved native","status":"in_progress","labels":["next","role:browser"]}]`)

		for _, tc := range []struct {
			name string
			opts DispatchOpts
		}{
			{"explicit --agent claude", DispatchOpts{Kind: "claude", By: cfg.operatorName()}},
			{"role:browser label", DispatchOpts{By: cfg.operatorName()}},
			{"explicit --role browser", DispatchOpts{Role: "browser", By: cfg.operatorName()}},
		} {
			if _, err := dispatch(cfg, newHerdr(), "fb-res", tc.opts); err == nil || !strings.Contains(err.Error(), "belongs to pi-rpc") {
				t.Errorf("%s: err = %v, want belongs to pi-rpc", tc.name, err)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "herdr.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("herdr was called despite pi-rpc reservation:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("implicit worker_backend=pi-rpc keeps default implementer on pi-rpc even when worker_agent=claude", func(t *testing.T) {
		t.Setenv("FAKE_BEAD", `[{"id":"fb-impl","title":"Default implementer","status":"open","labels":["next"]}]`)
		// Passing Focus: true proves the implicit implementer dispatch stayed on
		// pi-rpc (which rejects Focus: true) rather than falling back to herdr.
		if _, err := dispatch(cfg, newHerdr(), "fb-impl", DispatchOpts{Focus: true, By: cfg.operatorName()}); err == nil || !strings.Contains(err.Error(), "pi-rpc has no pane") {
			t.Fatalf("err = %v, want pi-rpc has no pane", err)
		}
	})
}

func TestFocusBeadUnderPiRPCDefault(t *testing.T) {
	dir := fakeRoleTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))

	repo, _ := initRPCTestGitRepo(t, "main")
	cfg := hostsConfig()
	cfg.Repo = repo
	cfg.BaseBranch = "main"
	cfg.WorkerBackend = rpcBackend
	cfg.WorkerAgent = "pi"
	cfg.Worktrees.Cow = worktreeCowOff
	cfg.Roles = map[string]RoleConfig{
		"browser": {Agent: "claude"},
	}

	t.Run("existing pi-rpc reservation fails closed without touching herdr", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		if err := writeTestJSON(filepath.Join(rpcDir("foc-rpc"), "worker.json"), rpcWorker{Bead: "foc-rpc", Cwd: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		if _, err := focusBead(cfg, newHerdr(), "foc-rpc", "", ""); err == nil || !strings.Contains(err.Error(), "belongs to pi-rpc and has no pane") {
			t.Fatalf("focusBead(existing pi-rpc) err = %v, want belongs to pi-rpc and has no pane", err)
		}
		if _, err := focusBead(cfg, newHerdr(), "foc-rpc", "claude", ""); err == nil || !strings.Contains(err.Error(), "belongs to pi-rpc and has no pane") {
			t.Fatalf("focusBead(existing pi-rpc, claude) err = %v, want belongs to pi-rpc and has no pane", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "herdr.log")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("herdr called for existing pi-rpc reservation:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("existing herdr worker is focused even when worker_backend=pi-rpc", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_LOCAL_AGENTS", `[{"name":"foc-herdr","kind":"claude","status":"idle","pane_id":"w2:p1"}]`)
		msg, err := focusBead(cfg, newHerdr(), "foc-herdr", "", "")
		if err != nil {
			t.Fatalf("focusBead(existing herdr): %v", err)
		}
		if !strings.Contains(msg, "focused the agent already on foc-herdr") {
			t.Fatalf("msg = %q, want focused the agent already on foc-herdr", msg)
		}
		if !hasLine(logLines(t, dir, "herdr"), "agent focus foc-herdr") {
			t.Fatalf("herdr.log missing focus:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("fresh non-pi role focuses new herdr pane", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEAD", `[{"id":"foc-br","title":"Browser focus","status":"open","labels":["next","role:browser"]}]`)
		msg, err := focusBead(cfg, newHerdr(), "foc-br", "", "")
		if err != nil {
			t.Fatalf("focusBead(browser): %v", err)
		}
		if !strings.Contains(msg, "started claude on foc-br") {
			t.Fatalf("msg = %q, want started claude on foc-br", msg)
		}
		if !slices.ContainsFunc(logLines(t, dir, "herdr"), func(l string) bool { return strings.Contains(l, "--focus") }) {
			t.Fatalf("expected --focus on herdr worktree/workspace create:\n%s", strings.Join(logLines(t, dir, "herdr"), "\n"))
		}
	})

	t.Run("fresh implementer bead dispatches pi-rpc without failing on Focus: true", func(t *testing.T) {
		_ = os.Remove(filepath.Join(dir, "herdr.log"))
		t.Setenv("FAKE_LOCAL_AGENTS", `[]`)
		t.Setenv("FAKE_BEAD", `[{"id":"foc-new","title":"Fresh native focus","status":"open","labels":["next"]}]`)
		stopSentinel := errors.New("test-stop-before-supervisor")
		prevStart := startRPCSupervisor
		startRPCSupervisor = func(string) error { return stopSentinel }
		t.Cleanup(func() { startRPCSupervisor = prevStart })

		_, err := focusBead(cfg, newHerdr(), "foc-new", "", "")
		if !errors.Is(err, stopSentinel) {
			t.Fatalf("focusBead err = %v, want %v (must not fail on Focus: true)", err, stopSentinel)
		}
		if !rpcExists("foc-new") {
			t.Fatalf("expected focusBead to create pi-rpc worker reservation for foc-new")
		}
	})
}

func TestBriefsAndGuidesUseQuartermasterTaskAndMemory(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := Bead{ID: "t-1234", Title: "Migrate task guidance", Status: StatusInProgress, Labels: []string{"rollout-target:dev"}}
	directCfg := Config{
		Repo:            "/r",
		Repos:           map[string]string{"infra": "/infra"},
		BranchPrefix:    "alice/",
		Operator:        "alice",
		CoordinatorName: "quartermaster",
	}
	delegatedCfg := directCfg
	delegatedCfg.CoordinatorMode = coordinatorModeDelegated

	roleFor := func(name string, wt bool) EffectiveRole {
		return EffectiveRole{Name: name, Worktree: wt, Brief: name}
	}
	h := ShiftHandoff{ShiftNumber: 2, Workdir: "/w/t-1234", Branch: "alice/t-1234", Worktree: true, Role: roleImplementer}
	dlg := Delegation{
		ID:        "dlg-0123456789ab",
		Bead:      b.ID,
		Goal:      "Check rollout status",
		State:     DelegationRunning,
		CreatedAt: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
	}

	samples := map[string]string{
		"implementer-github":          brief(b, "alice/t-1234", "/w/t-1234", "", ""),
		"implementer-no-github":       briefWithForge(b, "alice/t-1234", "/w/t-1234", "", "", false),
		"reviewer":                    briefForRoleWithForge(b, roleFor(roleReviewer, false), "", "/roles/t-1234", "/r", "", "", "", true),
		"investigator":                briefForRoleWithForge(b, roleFor(roleInvestigator, false), "", "/roles/t-1234", "/r", "", "", "", true),
		"rollout-github":              briefForRoleWithForge(b, roleFor(roleRollout, false), "", "/roles/t-1234", "/r", "", "", "", true),
		"rollout-no-github":           briefForRoleWithForge(b, roleFor(roleRollout, false), "", "/roles/t-1234", "/r", "", "", "", false),
		"autoresearch-github":         briefForRoleWithForge(b, roleFor(roleAutoresearch, true), "alice/t-1234", "/w/t-1234", "", "", "", "", true),
		"autoresearch-no-github":      briefForRoleWithForge(b, roleFor(roleAutoresearch, true), "alice/t-1234", "/w/t-1234", "", "", "", "", false),
		"coordinator-direct":          coordinatorGuide(directCfg),
		"coordinator-delegated":       coordinatorGuide(delegatedCfg),
		"coordinator-exec-delegation": coordinatorExecDelegationPrompt(dlg),
		"coordinator-exec-recovery":   coordinatorExecRecoveryPrompt([]Delegation{dlg}),
		"desk-guide":                  deskGuide(delegatedCfg),
		"worker-resume":               resumePrompt(b.ID),
		"chained-rollout-description": buildChainedRolloutDescription(b, "dev", nil),
		"shift-brief":                 buildShiftBrief(b, roleFor(roleImplementer, true), h, "/state/handoffs/t-1234.json", "", "", ""),
		"inbox-runner-prompt":         buildInboxRunnerPrompt(nil, nil, nil, nil, time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)),
		"blocker-wake-open":           blockerWakePrompt(b, []clearedBlocker{{Kind: clearedBlockerDep, BeadID: "t-0001"}}, nil),
		"blocker-wake-blocked":        blockerWakePrompt(Bead{ID: "t-1234", Status: StatusBlocked}, []clearedBlocker{{Kind: clearedBlockerDep, BeadID: "t-0001"}}, nil),
	}

	forbidden := []string{
		"bd prime",
		"bd show",
		"bd note",
		"bd update",
		"bd create",
		"bd dep",
		"bd label",
		"bd remember",
		"bd close",
		"`bd`",
		"Beads (bd)",
		"BEADS_DIR",
	}
	for name, text := range samples {
		if !strings.Contains(text, "quartermaster task ") {
			t.Errorf("%s does not reference quartermaster task:\n%s", name, text)
		}
		for _, bad := range forbidden {
			if strings.Contains(text, bad) {
				t.Errorf("%s still contains legacy %q:\n%s", name, bad, text)
			}
		}
	}
	for _, name := range []string{"implementer-github", "reviewer", "investigator", "rollout-github", "autoresearch-github", "coordinator-direct", "coordinator-delegated", "desk-guide"} {
		if !strings.Contains(samples[name], "quartermaster memory set ") {
			t.Errorf("%s lacks quartermaster memory set guidance", name)
		}
	}
}
