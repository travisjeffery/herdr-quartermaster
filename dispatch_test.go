package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDispatchAutonomyClassGatingForRolloutTargets(t *testing.T) {
	dir := fakeRoleTools(t)
	cfg := hostsConfig()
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
