package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// claudeLayer2Harness is a state dir and a fake herdr that logs its calls.
// FAKE_WORKSPACES is what `workspace list` returns. `agent list` shows Layer
// 2 once an `agent start` succeeded (until `pane close`). An `agent start`
// carrying --resume fails while FAKE_RESUME_FAILS is set, and every one
// fails while FAKE_START_FAILS is. No pi-rpc supervisor runs.
func claudeLayer2Harness(t *testing.T) (bin, calls string) {
	t.Helper()
	stubPiSupervisor(t, func() bool { return false }, nil)
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("QUARTERMASTER_ACTIVITY_HOOKS", "0")
	if err := os.MkdirAll(coordinatorHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "herdr")
	started := filepath.Join(dir, "started")
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$1 $2" in
"agent list") if [ -f ` + started + ` ]; then echo "{\"result\":{\"agents\":[{\"name\":\"quartermaster\",\"pane_id\":\"$(cat ` + started + `)\",\"cwd\":\"` + coordinatorHome() + `\"}]}}"; else echo '{"result":{"agents":[]}}'; fi ;;
"pane close") rm -f ` + started + `; echo '{"result":{}}' ;;
"workspace list") echo "{\"result\":{\"workspaces\":${FAKE_WORKSPACES:-[]}}}" ;;
"workspace create") echo '{"result":{"workspace":{"workspace_id":"w5"},"root_pane":{"pane_id":"w5:p1"}}}' ;;
"tab create") echo '{"result":{"tab":{"tab_id":"w5:t2"},"root_pane":{"pane_id":"w5:p2"}}}' ;;
"agent start")
  if [ -n "$FAKE_START_FAILS" ]; then echo '{"error":{"code":"agent_exited","message":"claude exited"}}' >&2; exit 1; fi
  case "$*" in *--resume*) if [ -n "$FAKE_RESUME_FAILS" ]; then echo '{"error":{"code":"agent_exited","message":"claude exited"}}' >&2; exit 1; fi ;; esac
  echo "$7" > ` + started + `
  echo '{"result":{}}' ;;
*) echo '{"result":{}}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func claudeLayer2Config() Config {
	cfg := delegatedTestConfig("pi")
	cfg.CoordinatorHarness = coordinatorHarnessClaude
	cfg.Agents = map[string]AgentConfig{"claude": {CoordinatorArgs: []string{"--model", "fable"}}}
	return cfg
}

// stubPiSupervisor replaces the pi-rpc supervisor the Claude harness
// retires; stop nil counts nothing.
func stubPiSupervisor(t *testing.T, live func() bool, stop func() error) {
	t.Helper()
	old := layer2PiSupervisor
	t.Cleanup(func() { layer2PiSupervisor = old })
	layer2PiSupervisor.live = live
	layer2PiSupervisor.stop = stop
	if stop == nil {
		layer2PiSupervisor.stop = func() error { return nil }
	}
	layer2PiSupervisor.wait, layer2PiSupervisor.poll = 200*time.Millisecond, 5*time.Millisecond
}

func stubTranscripts(t *testing.T, exists bool) {
	t.Helper()
	old := claudeTranscriptExists
	t.Cleanup(func() { claudeTranscriptExists = old })
	claudeTranscriptExists = func(string) bool { return exists }
}

func TestCoordinatorHarnessConfig(t *testing.T) {
	load := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("repo = \"/tmp/repo\"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}
	// Unset (claude) coordinator_agent defaults to the Claude harness.
	cfg, err := load(t, "coordinator_mode = \"delegated\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CoordinatorHarness != coordinatorHarnessClaude || !cfg.claudeLayer2() || cfg.execBackend() != execBackendHerdr || cfg.layer2Kind() != "claude" {
		t.Fatalf("default: harness %q, backend %q, kind %q", cfg.CoordinatorHarness, cfg.execBackend(), cfg.layer2Kind())
	}
	// Any other coordinator_agent keeps the old resolution exactly.
	cfg, err = load(t, "coordinator_agent = \"pi\"\ncoordinator_mode = \"delegated\"\n")
	if err != nil || cfg.CoordinatorHarness != "" || cfg.claudeLayer2() || cfg.execBackend() != rpcBackend || cfg.layer2Kind() != "pi" {
		t.Fatalf("coordinator_agent pi: %v, harness %q, backend %q", err, cfg.CoordinatorHarness, cfg.execBackend())
	}
	cfg, err = load(t, "coordinator_agent = \"codex\"\ncoordinator_mode = \"delegated\"\n")
	if err != nil || cfg.claudeLayer2() || cfg.execBackend() != execBackendHerdr || cfg.layer2Kind() != "codex" {
		t.Fatalf("coordinator_agent codex: %v, backend %q, kind %q", err, cfg.execBackend(), cfg.layer2Kind())
	}
	// An explicit Claude harness wins over coordinator_agent for Layer 2
	// only: the desk and the direct coordinator keep coordinator_agent.
	cfg, err = load(t, "coordinator_agent = \"pi\"\ncoordinator_mode = \"delegated\"\ncoordinator_harness = \"claude\"\n")
	if err != nil || !cfg.claudeLayer2() || cfg.execBackend() != execBackendHerdr || cfg.layer2Kind() != "claude" {
		t.Fatalf("explicit claude: %v, backend %q, kind %q", err, cfg.execBackend(), cfg.layer2Kind())
	}
	if cfg.CoordinatorAgent != "pi" || cfg.deskAgent() != "pi" {
		t.Fatalf("coordinator_agent %q, desk %q", cfg.CoordinatorAgent, cfg.deskAgent())
	}

	cfg, err = load(t, "coordinator_agent = \"pi\"\ncoordinator_mode = \"delegated\"\ncoordinator_harness = \"pi\"\n")
	if err != nil || cfg.claudeLayer2() || cfg.execBackend() != rpcBackend || cfg.layer2Kind() != "pi" {
		t.Fatalf("pi: %v, backend %q, kind %q", err, cfg.execBackend(), cfg.layer2Kind())
	}

	// An explicit pi-rpc exec_backend keeps the pi-rpc supervisor.
	cfg, err = load(t, "coordinator_agent = \"pi\"\ncoordinator_mode = \"delegated\"\n[delegated]\nexec_backend = \"pi-rpc\"\n")
	if err != nil || cfg.claudeLayer2() || cfg.execBackend() != rpcBackend {
		t.Fatalf("explicit pi-rpc: %v, harness %q, backend %q", err, cfg.CoordinatorHarness, cfg.execBackend())
	}

	if _, err := load(t, "coordinator_harness = \"codex\"\n"); err == nil || !strings.Contains(err.Error(), "unknown coordinator_harness") {
		t.Fatalf("bad harness: %v", err)
	}
	if _, err := load(t, "coordinator_agent = \"pi\"\ncoordinator_harness = \"claude\"\n[delegated]\nexec_backend = \"pi-rpc\"\n"); err == nil || !strings.Contains(err.Error(), "coordinator_harness") {
		t.Fatalf("claude with pi-rpc: %v", err)
	}

	// A Config built in code keeps the coordinator_agent choice.
	code := delegatedTestConfig("pi")
	if code.claudeLayer2() || code.execBackend() != rpcBackend || code.layer2Kind() != "pi" {
		t.Fatalf("code config: backend %q, kind %q", code.execBackend(), code.layer2Kind())
	}
	// Direct mode is untouched by the harness.
	direct := Config{CoordinatorAgent: "pi", CoordinatorHarness: coordinatorHarnessClaude}
	if direct.claudeLayer2() || direct.layer2Kind() != "pi" {
		t.Fatal("direct mode took the Claude harness")
	}
}

func TestStartClaudeLayer2(t *testing.T) {
	cfg := claudeLayer2Config()
	env := "pane run %s export BEADS_ACTOR='claude' QUARTERMASTER_LAYER='exec' " + coordinatorSessionEnv + "="

	t.Run("fresh in a new workers workspace", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubTranscripts(t, false)
		pane, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false)
		if err != nil || pane != "w5:p1" {
			t.Fatalf("start = %q, %v", pane, err)
		}
		got := herdrCalls(t, calls)
		for _, want := range []string{
			"workspace create --cwd " + coordinatorHome() + " --label quartermaster workers --no-focus\n",
			"tab rename w5:t1 coordinator\n",
			strings.Replace(env, "%s", "w5:p1", 1) + "'" + layer2SessionPath() + "'\n",
			"agent start quartermaster --kind claude --pane w5:p1 --timeout 30000 -- --model fable\n",
			"agent prompt quartermaster " + layer2FirstPrompt + "\n",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in:\n%s", want, got)
			}
		}
		if strings.Contains(got, "--focus") {
			t.Fatalf("Layer 2 took focus:\n%s", got)
		}
		if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "CLAUDE.md")); err != nil || !strings.Contains(string(b), "you are Layer 2") {
			t.Fatalf("guide %.60q, %v", b, err)
		}
	})

	t.Run("resumes the recorded session in the existing workspace", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubTranscripts(t, true)
		t.Setenv("FAKE_WORKSPACES", `[{"workspace_id":"w5","label":"quartermaster workers"}]`)
		if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-9"}); err != nil {
			t.Fatal(err)
		}
		pane, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false)
		if err != nil || pane != "w5:p2" {
			t.Fatalf("start = %q, %v", pane, err)
		}
		got := herdrCalls(t, calls)
		for _, want := range []string{
			"tab create --workspace w5 --cwd " + coordinatorHome() + " --label coordinator --no-focus\n",
			"agent start quartermaster --kind claude --pane w5:p2 --timeout 30000 -- --model fable --resume sess-9\n",
			"agent prompt quartermaster " + layer2ResumePrompt + "\n",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in:\n%s", want, got)
			}
		}
		if strings.Contains(got, "workspace create") || strings.Contains(got, layer2FirstPrompt) {
			t.Fatalf("resume made a workspace or sent the first prompt:\n%s", got)
		}
	})

	t.Run("a failed resume starts fresh in the same pane", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubTranscripts(t, true)
		t.Setenv("FAKE_RESUME_FAILS", "1")
		if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-gone"}); err != nil {
			t.Fatal(err)
		}
		if _, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false); err != nil {
			t.Fatal(err)
		}
		got := herdrCalls(t, calls)
		resume := strings.Index(got, "-- --model fable --resume sess-gone\n")
		fresh := strings.Index(got, "agent start quartermaster --kind claude --pane w5:p1 --timeout 30000 -- --model fable\n")
		if resume < 0 || fresh < resume || !strings.Contains(got, "agent prompt quartermaster "+layer2FirstPrompt) {
			t.Fatalf("calls:\n%s", got)
		}
	})

	t.Run("a missing transcript is not resumed", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubTranscripts(t, false)
		if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-old"}); err != nil {
			t.Fatal(err)
		}
		if _, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false); err != nil {
			t.Fatal(err)
		}
		if got := herdrCalls(t, calls); strings.Contains(got, "--resume") {
			t.Fatalf("resumed without a transcript:\n%s", got)
		}
	})

	t.Run("the pi harness keeps its own workspace", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		c := delegatedTestConfig("claude") // herdr Layer 2, no Claude harness
		if _, err := startHerdrLayer2(c, Herdr{bin: bin}, "", false); err != nil {
			t.Fatal(err)
		}
		got := herdrCalls(t, calls)
		if !strings.Contains(got, "workspace create --cwd "+coordinatorHome()+" --label quartermaster --no-focus\n") || strings.Contains(got, coordinatorSessionEnv) {
			t.Fatalf("calls:\n%s", got)
		}
	})
}

func TestActivityEmitRecordsLayer2Session(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "claude-session.json")
	emit := func(env map[string]string, payload string) {
		t.Helper()
		err := activityEmitOnce(context.Background(), activityEmitEnv{
			Getenv: func(k string) string { return env[k] },
			Stdin:  strings.NewReader(payload),
			Record: func(context.Context, store.ActivityEvent) (store.ActivityEvent, error) {
				return store.ActivityEvent{}, nil
			},
		}, []string{"--harness", "claude"})
		if err != nil {
			t.Fatal(err)
		}
	}
	emit(map[string]string{}, `{"session_id":"s-1","hook_event_name":"SessionStart"}`)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recorded without the env: %v", err)
	}
	env := map[string]string{coordinatorSessionEnv: path}
	emit(env, `{"session_id":"s-1","hook_event_name":"SessionStart"}`)
	var s layer2Session
	if err := rpcLoad(path, &s); err != nil || s.SessionID != "s-1" {
		t.Fatalf("session = %+v, %v", s, err)
	}
	// A payload without a session ID never overwrites the real one.
	emit(env, `{"hook_event_name":"Stop"}`)
	if err := rpcLoad(path, &s); err != nil || s.SessionID != "s-1" {
		t.Fatalf("after stand-in: %+v, %v", s, err)
	}
	emit(env, `{"session_id":"s-2","hook_event_name":"SessionStart"}`)
	if err := rpcLoad(path, &s); err != nil || s.SessionID != "s-2" {
		t.Fatalf("after new session: %+v, %v", s, err)
	}
}

func TestReviveClaudeLayer2(t *testing.T) {
	cfg := claudeLayer2Config()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	type rec struct{ starts, retires int }
	run := func(cfg Config, st *TickerState, agents map[string]Agent, complete bool, startErr error, at time.Time) rec {
		var r rec
		reviveClaudeLayer2(cfg, st, agents, complete, at, claudeLayer2ReviveEnv{
			start:  func() (string, error) { r.starts++; return "w5:p1", startErr },
			retire: func() error { r.retires++; return nil },
			logf:   func(string, ...any) {},
		})
		return r
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	live := map[string]Agent{"quartermaster": {Name: "quartermaster", PaneID: "w5:p1", Cwd: coordinatorHome()}}

	// Listed: nothing starts, but a pi-rpc supervisor beside it is retired.
	st := &TickerState{Layer2Revive: now.Add(-time.Hour), Layer2ReviveFailures: 3}
	if r := run(cfg, st, live, true, nil, now); r.starts != 0 || r.retires != 1 || !st.Layer2Revive.IsZero() || st.Layer2ReviveFailures != 0 {
		t.Fatalf("live agent: %+v, state %+v", r, st)
	}
	if r := run(cfg, st, map[string]Agent{}, false, nil, now); r.starts != 0 {
		t.Fatal("revived on a partial listing")
	}
	if r := run(cfg, st, map[string]Agent{}, true, nil, now); r.starts != 1 {
		t.Fatalf("missing agent: %+v", r)
	}
	if r := run(cfg, st, map[string]Agent{}, true, nil, now.Add(time.Minute)); r.starts != 0 {
		t.Fatal("revived inside the backoff")
	}

	// Failures back off exponentially: 4m after one, 8m after two, capped.
	st = &TickerState{}
	boom := errors.New("boom")
	at := now
	if r := run(cfg, st, map[string]Agent{}, true, boom, at); r.starts != 1 || st.Layer2ReviveFailures != 1 {
		t.Fatalf("first failure: %+v, %+v", r, st)
	}
	if r := run(cfg, st, map[string]Agent{}, true, boom, at.Add(3*time.Minute)); r.starts != 0 {
		t.Fatal("retried inside the doubled backoff")
	}
	at = at.Add(4 * time.Minute)
	if r := run(cfg, st, map[string]Agent{}, true, boom, at); r.starts != 1 || st.Layer2ReviveFailures != 2 {
		t.Fatalf("second failure: %+v, %+v", r, st)
	}
	if r := run(cfg, st, map[string]Agent{}, true, nil, at.Add(7*time.Minute)); r.starts != 0 {
		t.Fatal("retried inside 8m")
	}
	if r := run(cfg, st, map[string]Agent{}, true, nil, at.Add(8*time.Minute)); r.starts != 1 || st.Layer2ReviveFailures != 0 {
		t.Fatalf("success after failures: %+v, %+v", r, st)
	}
	if got := layer2ReviveWait(10); got != layer2ReviveMaxBackoff {
		t.Fatalf("cap = %v", got)
	}

	// A pi-rpc supervisor still finishing its turn is no failure.
	st = &TickerState{}
	if run(cfg, st, map[string]Agent{}, true, errPiSupervisorStopping, now); st.Layer2ReviveFailures != 0 || !st.Layer2Revive.IsZero() {
		t.Fatalf("stopping supervisor counted as failure: %+v", st)
	}
	// The pi harness is never revived or retired here.
	if r := run(delegatedTestConfig("pi"), &TickerState{}, map[string]Agent{}, true, nil, now); r.starts != 0 || r.retires != 0 {
		t.Fatalf("pi harness: %+v", r)
	}
}

func TestClaudeLayer2Wake(t *testing.T) {
	cfg := claudeLayer2Config()
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	events := []InboxItem{
		{Event: Event{At: base.Add(-time.Hour), Bead: "old-1", Kind: "ci_failed", Summary: "already told"}},
		{Event: Event{At: base.Add(time.Minute), Bead: "new-1", Kind: "ci_failed", Summary: "first"}, File: "/inbox/1.json"},
		{Event: Event{At: base.Add(2 * time.Minute), Bead: "new-2", Kind: "pr_merged", Summary: "second"}},
		{Event: Event{At: base.Add(3 * time.Minute), Kind: EventCoordinatorExecDown, Summary: "not a wake"}},
	}
	wake := claudeLayer2Wake(events, base, base.Add(5*time.Minute), cfg)
	for _, want := range []string{coordinatorExecInboxTag, "new-1 [ci_failed] first", "file: /inbox/1.json", "new-2 [pr_merged] second", "automated, not the user"} {
		if !strings.Contains(wake, want) {
			t.Fatalf("missing %q in:\n%s", want, wake)
		}
	}
	if strings.Contains(wake, "old-1") || strings.Contains(wake, "not a wake") {
		t.Fatalf("wake lists old or excluded items:\n%s", wake)
	}
	if got := claudeLayer2Wake(events, base.Add(10*time.Minute), base.Add(11*time.Minute), cfg); got != "" {
		t.Fatalf("nothing new, wake = %q", got)
	}
	if got := claudeLayer2Wake(events, time.Time{}, base.Add(5*time.Minute), cfg); !strings.Contains(got, "old-1") {
		t.Fatalf("first wake should list everything:\n%s", got)
	}
}

func TestRestartClaudeLayer2Cmd(t *testing.T) {
	cfg := claudeLayer2Config()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	stubTranscripts(t, true)
	if err := os.MkdirAll(coordinatorHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	var closed []string
	starts, running := 0, true
	env := coordinatorCLIEnv{
		agents: func() ([]Agent, error) {
			if !running {
				return nil, nil
			}
			return []Agent{{Name: "quartermaster", PaneID: "w5:p3", Cwd: coordinatorHome()}}, nil
		},
		closePane:   func(p string) error { closed = append(closed, p); running = false; return nil },
		startLayer2: func(string, bool) (string, error) { starts++; running = true; return "w5:p4", nil },
		getenv:      func(string) string { return "" },
	}
	if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-r"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := coordinatorSubCmd(cfg, env, []string{"restart"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(closed) != 1 || closed[0] != "w5:p3" || starts != 1 || !strings.Contains(out.String(), "resuming session sess-r") {
		t.Fatalf("restart: closed %v, starts %d, out %q", closed, starts, out.String())
	}
	out.Reset()
	if err := coordinatorSubCmd(cfg, env, []string{"restart", "--fresh"}, &out); err != nil {
		t.Fatal(err)
	}
	if s := loadLayer2Session(); s.SessionID != "" || s.Forgotten != "sess-r" || !strings.Contains(out.String(), "a fresh session") {
		t.Fatalf("--fresh: session %+v, out %q", s, out.String())
	}
	env.getenv = func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}
	if err := coordinatorSubCmd(cfg, env, []string{"restart"}, &out); err == nil || !strings.Contains(err.Error(), "operator control") {
		t.Fatalf("Layer 2 caller: %v", err)
	}
}

// Under the Claude harness the ticker's inbox wake lists every item since
// the last wake in one prompt, not just a count.
func TestTickerNudgeClaudeLayer2ListsItems(t *testing.T) {
	toolDir := fakeTools(t)
	now := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.CoordinatorAgent = "pi"
	cfg.CoordinatorMode = coordinatorModeDelegated
	cfg.CoordinatorHarness = coordinatorHarnessClaude
	cfg.Nudge = true
	cfg.IdleSeconds = 10
	for i, s := range []string{"first merged", "second merged"} {
		if err := writeEvent(Event{Bead: "task-" + string(rune('a'+i)), Kind: EventMerged, Summary: s, At: now.Add(time.Duration(i-2) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	// No agent kind reported: the harness, not coordinator_agent = pi,
	// says it is not a pi coordinator.
	coord := Agent{Name: cfg.CoordinatorName, PaneID: "w:c1", Status: "idle", Seq: 1}
	ticker := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	st := &TickerState{CoordReady: now.Add(-time.Minute), CoordSeq: 1, LastNudge: now.Add(-time.Hour)}
	ticker.nudgeCoordinator(st, map[string]Agent{coord.Name: coord}, now)
	if !st.LastNudge.Equal(now) {
		t.Fatalf("LastNudge = %v, want %v", st.LastNudge, now)
	}
	got := strings.Join(logLines(t, toolDir, "herdr"), "\n")
	for _, want := range []string{"agent prompt w:c1 " + coordinatorExecInboxTag, "task-a [merged] first merged", "task-b [merged] second merged", clocksHeaderTag} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}
