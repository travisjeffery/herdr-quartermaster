package main

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// A Claude start stops a live pi-rpc supervisor and waits until it is gone;
// one that outlives the wait leaves no tab behind and starts nothing.
func TestStartClaudeLayer2RetiresPiSupervisor(t *testing.T) {
	cfg := claudeLayer2Config()

	t.Run("stopped and gone before the tab opens", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubTranscripts(t, false)
		alive, stops := 3, 0
		stubPiSupervisor(t, func() bool { alive--; return alive > 0 }, func() error { stops++; return nil })
		if _, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false); err != nil {
			t.Fatal(err)
		}
		if stops != 1 || alive > 0 || !strings.Contains(herdrCalls(t, calls), "agent start quartermaster") {
			t.Fatalf("stops %d, alive %d, calls:\n%s", stops, alive, herdrCalls(t, calls))
		}
	})

	t.Run("one still finishing its turn starts nothing", func(t *testing.T) {
		bin, calls := claudeLayer2Harness(t)
		stubPiSupervisor(t, func() bool { return true }, nil)
		if _, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false); !errors.Is(err, errPiSupervisorStopping) {
			t.Fatalf("err = %v", err)
		}
		if got := herdrCalls(t, calls); strings.Contains(got, "workspace create") || strings.Contains(got, "agent start") {
			t.Fatalf("started beside a live pi-rpc supervisor:\n%s", got)
		}
	})

	t.Run("an already-listed Claude Layer 2 retires it too", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		stops := 0
		stubPiSupervisor(t, func() bool { return stops == 0 }, func() error { stops++; return nil })
		byName := map[string]Agent{"quartermaster": {Name: "quartermaster", PaneID: "w5:p1", Cwd: coordinatorHome()}}
		if _, err := ensureLayer2(cfg, Herdr{}, byName); err != nil || stops != 1 {
			t.Fatalf("ensureLayer2: %v, stops %d", err, stops)
		}
		stops = 0
		env := coordinatorCLIEnv{startLayer2: func(string, bool) (string, error) { t.Fatal("started a second Layer 2"); return "", nil }}
		if _, err := startLayer2Live(cfg, env, byName, "", false); err != nil || stops != 1 {
			t.Fatalf("startLayer2Live: %v, stops %d", err, stops)
		}
	})
}

// Starts are serialized and re-list agents under the lock: racing callers
// open one coordinator tab, and a later start returns the first's pane.
func TestStartClaudeLayer2Serialized(t *testing.T) {
	cfg := claudeLayer2Config()
	bin, calls := claudeLayer2Harness(t)
	stubTranscripts(t, false)
	const n = 4
	type res struct {
		pane string
		err  error
	}
	out := make(chan res, n)
	for range n {
		go func() {
			p, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false)
			out <- res{p, err}
		}()
	}
	for range n {
		r := <-out
		if r.err != nil || r.pane != "w5:p1" {
			t.Fatalf("start = %q, %v", r.pane, r.err)
		}
	}
	got := herdrCalls(t, calls)
	if c := strings.Count(got, "agent start "); c != 1 {
		t.Fatalf("%d agent starts:\n%s", c, got)
	}
	if c := strings.Count(got, "workspace create"); c != 1 {
		t.Fatalf("%d workspaces:\n%s", c, got)
	}
}

// A start that fails after opening its tab closes it.
func TestStartClaudeLayer2FailureClosesTab(t *testing.T) {
	cfg := claudeLayer2Config()
	bin, calls := claudeLayer2Harness(t)
	stubTranscripts(t, false)
	t.Setenv("FAKE_START_FAILS", "1")
	pane, err := startHerdrLayer2(cfg, Herdr{bin: bin}, "", false)
	if err == nil || pane != "" {
		t.Fatalf("start = %q, %v", pane, err)
	}
	if got := herdrCalls(t, calls); !strings.Contains(got, "pane close w5:p1\n") {
		t.Fatalf("tab left behind:\n%s", got)
	}
}

// restart --fresh waits for the old Layer 2 to go, and a late hook from
// the forgotten session never records it again.
func TestRestartClaudeLayer2FreshIsNotUndone(t *testing.T) {
	cfg := claudeLayer2Config()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	stubTranscripts(t, true)
	oldWait, oldPoll := layer2GoneWait, layer2GonePoll
	t.Cleanup(func() { layer2GoneWait, layer2GonePoll = oldWait, oldPoll })
	layer2GoneWait, layer2GonePoll = time.Second, time.Millisecond
	if err := os.MkdirAll(coordinatorHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-old"}); err != nil {
		t.Fatal(err)
	}
	lists := 0
	closed := false
	env := coordinatorCLIEnv{
		agents: func() ([]Agent, error) {
			lists++
			// herdr keeps listing it for a moment after the close.
			if !closed || lists < 4 {
				return []Agent{{Name: "quartermaster", PaneID: "w5:p3", Cwd: coordinatorHome()}}, nil
			}
			return nil, nil
		},
		closePane: func(string) error { closed = true; return nil },
		startLayer2: func(string, bool) (string, error) {
			if s := loadLayer2Session(); s.SessionID != "" {
				t.Fatalf("started before the session was forgotten: %+v", s)
			}
			return "w5:p4", nil
		},
		getenv: func(string) string { return "" },
	}
	var out bytes.Buffer
	if err := coordinatorSubCmd(cfg, env, []string{"restart", "--fresh"}, &out); err != nil {
		t.Fatal(err)
	}
	if lists < 4 || !strings.Contains(out.String(), "a fresh session") {
		t.Fatalf("lists %d, out %q", lists, out.String())
	}
	getenv := func(k string) string {
		if k == coordinatorSessionEnv {
			return layer2SessionPath()
		}
		return ""
	}
	noteLayer2SessionEvent(getenv, "sess-old", time.Now())
	if s := loadLayer2Session(); s.SessionID != "" || s.Forgotten != "sess-old" {
		t.Fatalf("late hook undid --fresh: %+v", s)
	}
	noteLayer2SessionEvent(getenv, "sess-new", time.Now())
	if s := loadLayer2Session(); s.SessionID != "sess-new" {
		t.Fatalf("new session not recorded: %+v", s)
	}

	// A Layer 2 herdr never stops listing leaves the restart refused.
	env.agents = func() ([]Agent, error) {
		return []Agent{{Name: "quartermaster", PaneID: "w5:p4", Cwd: coordinatorHome()}}, nil
	}
	env.startLayer2 = func(string, bool) (string, error) { t.Fatal("started beside the old one"); return "", nil }
	if err := coordinatorSubCmd(cfg, env, []string{"restart"}, &out); err == nil || !strings.Contains(err.Error(), "still lists") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeLayer2StatusLine(t *testing.T) {
	cfg := claudeLayer2Config()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(coordinatorHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := layer2LayerStatus(cfg, map[string]Agent{}, nil).line(); got != "claude down, no session to resume" {
		t.Fatalf("down: %q", got)
	}
	if err := rpcSave(layer2SessionPath(), layer2Session{SessionID: "sess-7"}); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]string{"idle": "idle", "done": "idle", "working": "working", "blocked": "blocked"} {
		byName := map[string]Agent{"quartermaster": {Name: "quartermaster", PaneID: "w5:p1", Status: status, Cwd: coordinatorHome()}}
		if got := layer2LayerStatus(cfg, byName, nil).line(); got != "claude "+want+", pane w5:p1" {
			t.Fatalf("%s: %q", status, got)
		}
	}
	// A herdr Layer 2 without the harness keeps its own line.
	pi := delegatedTestConfig("claude")
	byName := map[string]Agent{"quartermaster": {Name: "quartermaster", PaneID: "w5:p1", Status: "idle", Cwd: coordinatorHome()}}
	if got := layer2LayerStatus(pi, byName, nil).line(); strings.HasPrefix(got, "claude idle, pane") {
		t.Fatalf("herdr Layer 2 without the harness: %q", got)
	}
}
