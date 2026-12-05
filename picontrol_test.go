package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// harness runs the real extension (pi/quartermaster.ts) under node with a
// fake pi (testdata/pi-harness.mjs), listening on the control socket of the
// worker named name.
type harness struct {
	t     *testing.T
	stdin io.WriteCloser
	lines chan map[string]any
}

func startHarness(t *testing.T, name string) *harness {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	// The guard hook: deny a command naming "deny", ask about the rest.
	hook := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(hook, []byte(`#!/bin/sh
IFS= read -r line || true
case "$line" in
  *deny*)
    printf '%s\n' '{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"never this"}}'
    ;;
  *)
    printf '%s\n' '{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"force push rewrites history"}}'
    ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_PI_BASH_HOOKS", hook)
	ext, err := filepath.Abs("pi/quartermaster.ts")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", "testdata/pi-harness.mjs", ext, piControlSocket(name))
	cmd.Stderr = io.Discard
	h := &harness{t: t, lines: make(chan map[string]any, 100)}
	h.stdin, _ = cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skipf("node: %v", err)
	}
	t.Cleanup(func() { h.stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				h.lines <- m
			}
		}
		close(h.lines)
	}()
	h.next(func(m map[string]any) bool { return m["ready"] == true })
	return h
}

func (h *harness) send(line string) {
	h.t.Helper()
	if _, err := io.WriteString(h.stdin, line+"\n"); err != nil {
		h.t.Fatal(err)
	}
}

// next waits for the harness line match accepts, returning the lines before it too.
func (h *harness) next(match func(map[string]any) bool) (map[string]any, []map[string]any) {
	h.t.Helper()
	var seen []map[string]any
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-h.lines:
			if !ok {
				h.t.Fatalf("harness exited; saw %v", seen)
			}
			if match(m) {
				return m, seen
			}
			seen = append(seen, m)
		case <-timeout:
			h.t.Fatalf("timed out; saw %v", seen)
		}
	}
}

func writeAskConfig(t *testing.T, ask []string, timeout float64) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"ask": ask, "ask_timeout_seconds": timeout})
	if err := os.WriteFile(filepath.Join(piControlDir(), "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPiControlSocketAndToken(t *testing.T) {
	startHarness(t, "b-1")
	for _, f := range []string{piControlDir(), piControlSocket("b-1"), piControlSocket("b-1") + ".token"} {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o600)
		if fi.IsDir() {
			want = 0o700
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", f, fi.Mode().Perm(), want)
		}
	}
	c, ok := piControlFor("b-1")
	if !ok {
		t.Fatal("no control channel")
	}
	bad := c
	bad.token = strings.Repeat("0", len(c.token))
	if _, err := bad.Ask(); err == nil || !strings.Contains(err.Error(), "bad token") {
		t.Errorf("wrong token: err = %v", err)
	}
	if _, ok := piControlFor("b-2"); ok {
		t.Error("another worker's channel")
	}
}

// A prompt over the socket is a user message: queued as a follow-up while a
// turn runs, sent at once when idle, and recorded as from quartermaster.
func TestPiControlPrompt(t *testing.T) {
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	h.send("idle false")
	// Wait for the harness to process the line before the prompt arrives.
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	queued, err := c.Prompt("PR #3 has failing checks")
	if err != nil || !queued {
		t.Fatalf("busy prompt: queued %v, err %v", queued, err)
	}
	m, seen := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if m["deliverAs"] != "followUp" {
		t.Errorf("delivered as %v", m["deliverAs"])
	}
	if !hasEntry(seen, "quartermaster.input", "source", "quartermaster") {
		t.Errorf("source not recorded: %v", seen)
	}
	h.send("idle true")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && v })
	if queued, err := c.Prompt("carry on"); err != nil || queued {
		t.Fatalf("idle prompt: queued %v, err %v", queued, err)
	}
	if m, _ := h.next(func(m map[string]any) bool { return m["user"] != nil }); m["deliverAs"] != nil {
		t.Errorf("idle prompt delivered as %v", m["deliverAs"])
	}
	if _, err := c.Prompt("  "); err == nil {
		t.Error("an empty prompt was taken")
	}
}

func hasEntry(lines []map[string]any, entry, key, val string) bool {
	for _, m := range lines {
		if d, ok := m["data"].(map[string]any); ok && m["entry"] == entry && d[key] == val {
			return true
		}
	}
	return false
}

// A guarded command on the ask list waits for quartermaster's answer; one
// off it, or one a hook denies, blocks as before; no answer in time blocks.
func TestPiControlAsk(t *testing.T) {
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	if ask, err := c.Ask(); err != nil || ask != nil {
		t.Fatalf("ask before any: %v, %v", ask, err)
	}

	// The list starts empty: the ask blocks at once, with the hand-off.
	h.send("tool git push --force")
	m, _ := h.next(func(m map[string]any) bool { return m["tool"] != nil })
	if m["block"] != true || !strings.Contains(m["reason"].(string), "RUN: note") {
		t.Fatalf("empty ask list: %v", m)
	}

	writeAskConfig(t, []string{`^git push --force`}, 30)
	h.send("tool git push --force origin x")
	var ask *piAsk
	for deadline := time.Now().Add(5 * time.Second); ask == nil && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		ask, _ = c.Ask()
	}
	if ask == nil || ask.Command != "git push --force origin x" || ask.Reason != "force push rewrites history" || len(ask.Options) != 2 {
		t.Fatalf("ask = %+v", ask)
	}
	if err := c.Answer("nope", 1, "TJ"); err == nil {
		t.Error("answered an ask that isn't waiting")
	}
	if err := c.Answer(ask.ID, 3, "TJ"); err == nil {
		t.Error("answered with no such option")
	}
	if err := c.Answer(ask.ID, 1, "TJ"); err != nil {
		t.Fatal(err)
	}
	m, seen := h.next(func(m map[string]any) bool { return m["tool"] != nil })
	if m["block"] != false {
		t.Errorf("yes still blocked: %v", m)
	}
	if !hasEntry(seen, "quartermaster.ask", "id", ask.ID) || !hasEntry(seen, "quartermaster.answer", "by", "TJ") {
		t.Errorf("session entries: %v", seen)
	}
	if a, _ := c.Ask(); a != nil {
		t.Errorf("answered ask still waiting: %+v", a)
	}

	// No.
	h.send("tool git push --force again")
	for ask = nil; ask == nil; ask, _ = c.Ask() {
		time.Sleep(5 * time.Millisecond)
	}
	if err := c.Answer(ask.ID, 2, "coordinator"); err != nil {
		t.Fatal(err)
	}
	if m, _ := h.next(func(m map[string]any) bool { return m["tool"] != nil }); m["block"] != true || !strings.Contains(m["reason"].(string), "Declined through quartermaster by coordinator") {
		t.Errorf("no: %v", m)
	}

	// A command off the list, and a hook's deny, block without asking.
	h.send("tool git status")
	if m, _ := h.next(func(m map[string]any) bool { return m["tool"] != nil }); m["block"] != true {
		t.Errorf("off the list: %v", m)
	}
	h.send("tool git push --force deny")
	if m, _ := h.next(func(m map[string]any) bool { return m["tool"] != nil }); m["block"] != true || !strings.Contains(m["reason"].(string), "never this") {
		t.Errorf("deny: %v", m)
	}

	// Nobody answers.
	writeAskConfig(t, []string{`^git push --force`}, 0.06)
	h.send("tool git push --force late")
	m, _ = h.next(func(m map[string]any) bool { return m["tool"] != nil })
	if m["block"] != true || !strings.Contains(m["reason"].(string), "no answer in time") || !strings.Contains(m["reason"].(string), "RUN: note") {
		t.Errorf("timeout: %v", m)
	}

	h.send("shutdown")
	h.next(func(m map[string]any) bool { return m["shutdown"] == true })
	if _, ok := piControlFor("b-1"); ok {
		t.Error("socket left behind after shutdown")
	}
}

func TestPiAskPrompt(t *testing.T) {
	a := piAsk{ID: "1-abc", Command: "git push --force", Reason: "rewrites history", Options: []string{"Yes, run it", "No, block it"}}
	p := a.prompt()
	if p.Summary() != "pi guard asks: Bash command: git push --force" || p.Choices() != "1 Yes, run it · 2 No, block it" || !p.Numbered || p.askID != "1-abc" {
		t.Errorf("prompt = %+v", p)
	}
	b := a
	b.ID = "2-def"
	if b.prompt().Hash == p.Hash {
		t.Error("the same command asked twice hashes the same")
	}
	if a.prompt().Hash != p.Hash {
		t.Error("hash not stable")
	}
}

// quartermaster prompt and answer reach a pi worker's ask over its socket,
// with the same hash and autonomy checks as a prompt on screen.
func TestAnswerPiAsk(t *testing.T) {
	ask := &piAsk{ID: "1-abc", Command: "git push --force", Reason: "r", Options: []string{"Yes, run it", "No, block it"}}
	var answered []string
	f := &fakePane{screens: []string{"nothing on screen"}, level: 4}
	env := f.env()
	env.piAsk = func(host string, a *Agent) (*piAsk, bool, error) { return ask, true, nil }
	env.piAnswer = func(a *Agent, id string, choice int, by string) error {
		answered = append(answered, a.Name+" "+id+" "+string(rune('0'+choice))+" "+by)
		ask = nil
		return nil
	}
	p := ask.prompt()
	out, err := showPrompt(env, "b-1")
	if err != nil || !strings.Contains(out, "["+p.Hash+"]") || !strings.Contains(out, "git push --force") {
		t.Fatalf("show: %q, %v", out, err)
	}
	if _, err := answerPrompt(env, "b-1", "1", "deadbeef", "coordinator", 2); err == nil || !strings.Contains(err.Error(), "the prompt changed") {
		t.Errorf("wrong hash: %v", err)
	}
	if _, err := answerPrompt(env, "b-1", "1", p.Hash, "coordinator", 5); !errors.Is(err, errNotAutonomous) {
		t.Errorf("above level: %v", err)
	}
	if len(answered) != 0 || len(f.sent) != 0 {
		t.Fatalf("answered %q, keys %q", answered, f.sent)
	}
	if _, err := answerPrompt(env, "b-1", "yes", p.Hash, "coordinator", 2); err != nil {
		t.Fatal(err)
	}
	if len(answered) != 1 || answered[0] != "b-1 1-abc 1 coordinator" || len(f.sent) != 0 {
		t.Errorf("answered %q, keys %q", answered, f.sent)
	}
	if len(f.notes) != 1 || !strings.HasPrefix(f.notes[0], "AUTO: [coordinator L4 C2] PROMPT ANSWERED: 1 Yes, run it to pi guard asks: Bash command: git push --force ["+p.Hash+"]") {
		t.Errorf("notes = %q", f.notes)
	}
	// Nothing waiting: no prompt, and the screen isn't read instead.
	if _, err := showPrompt(env, "b-1"); !errors.Is(err, errNoPrompt) {
		t.Errorf("after: %v", err)
	}
}

// Without a control socket a pi worker is prompted through its pane.
func TestPromptPiAgentFallsBack(t *testing.T) {
	dir := fakeTools(t)
	a := Agent{Name: "b-1", PaneID: "w1:p1", Session: AgentSession{Agent: "pi"}}
	via, err := promptPiAgent(newHerdr(), a, "hello")
	if err != nil || via {
		t.Fatalf("via socket %v, err %v", via, err)
	}
	if !hasLine(logLines(t, dir, "herdr"), "agent prompt w1:p1 hello") {
		t.Errorf("herdr calls: %q", logLines(t, dir, "herdr"))
	}
}

func TestValidatePiAsk(t *testing.T) {
	cfg := defaultConfig()
	cfg.Agents = map[string]AgentConfig{"pi": {Ask: []string{`^git push --force`}, AskTimeout: "5m"}}
	if err := cfg.validateAgents(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []map[string]AgentConfig{
		{"pi": {Ask: []string{`(`}}},
		{"pi": {AskTimeout: "soon"}},
		{"pi": {AskTimeout: "-1m"}},
		{"claude": {Ask: []string{"x"}}},
	} {
		cfg.Agents = bad
		if err := cfg.validateAgents(); err == nil {
			t.Errorf("%v passed", bad)
		}
	}
}

func TestWritePiControlConfig(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Agents = map[string]AgentConfig{"pi": {Ask: []string{`^git push --force`}, AskTimeout: "90s"}}
	if err := cfg.writePiControlConfig(); err != nil {
		t.Fatal(err)
	}
	var got piControlConfig
	b, _ := os.ReadFile(filepath.Join(piControlDir(), "config.json"))
	if err := json.Unmarshal(b, &got); err != nil || len(got.Ask) != 1 || got.AskTimeout != 90 {
		t.Errorf("config = %s, %v", b, err)
	}
}

// A socket nothing listens on, as a killed pi leaves, reads as no socket.
func TestPiAskOfStaleSocket(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", piControlSocket("b-1"))
	if err != nil {
		t.Fatal(err)
	}
	// Closing a unix listener removes its file; keep it, as SIGKILL would.
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if err := os.WriteFile(piControlSocket("b-1")+".token", []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Name: "b-1", Session: AgentSession{Agent: "pi"}}
	if _, ok := piControlFor("b-1"); !ok {
		t.Fatal("stale socket not found at all")
	}
	if ask, ok, err := piAskOf(localHost, a); ok || ask != nil || err != nil {
		t.Errorf("stale socket: %v %v %v", ask, ok, err)
	}
	// A remote agent of the same name never reads the local socket.
	a.Host = "server"
	if _, ok, _ := piAskOf(localHost, a); ok {
		t.Error("remote agent read the local socket")
	}
}

// A steer over the socket goes into the running turn as pi's steer
// delivery, recorded as from quartermaster; the default prompt still queues
// a follow-up; ping lists steer. At rest a steer is refused and pi gets
// nothing, as it does for a mode it doesn't know.
func TestPiControlSteer(t *testing.T) {
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	if p, err := c.Ping(); err != nil || !p.Idle || !p.can(piModeSteer) || p.can("shout") {
		t.Fatalf("ping = %+v, %v", p, err)
	}
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	if p, err := c.Ping(); err != nil || p.Idle || !slices.Equal(p.Capabilities, []string{piModeSteer}) {
		t.Fatalf("busy ping = %+v, %v", p, err)
	}
	steered, err := c.Steer("stop before you push")
	if err != nil || !steered {
		t.Fatalf("busy steer: steered %v, err %v", steered, err)
	}
	m, seen := h.next(func(m map[string]any) bool { return m["user"] != nil })
	if m["user"] != "stop before you push" || m["deliverAs"] != "steer" {
		t.Errorf("steer delivered as %v", m)
	}
	if !hasEntry(seen, "quartermaster.input", "source", "quartermaster") {
		t.Errorf("source not recorded: %v", seen)
	}
	if queued, err := c.Prompt("then summarize"); err != nil || !queued {
		t.Fatalf("busy prompt: queued %v, err %v", queued, err)
	}
	if m, _ := h.next(func(m map[string]any) bool { return m["user"] != nil }); m["user"] != "then summarize" || m["deliverAs"] != "followUp" {
		t.Errorf("default prompt delivered as %v", m)
	}
	if _, err := c.prompt("louder", "shout"); err == nil || !strings.Contains(err.Error(), `unknown prompt mode "shout"`) {
		t.Errorf("unknown mode: %v", err)
	}

	h.send("idle true")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && v })
	if steered, err := c.Steer("too late"); err == nil || steered || !strings.Contains(err.Error(), "nothing to steer; nothing was sent") {
		t.Errorf("idle steer: steered %v, err %v", steered, err)
	}
	h.send("idle false")
	if _, seen := h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v }); len(seen) != 0 {
		t.Errorf("a refused prompt reached pi: %v", seen)
	}
}

// A native worker's prompts go through its supervisor, so its guard socket
// offers no prompt mode, and refuses a steer as it refuses any prompt.
func TestPiControlSteerNativeOffersNone(t *testing.T) {
	t.Setenv("QUARTERMASTER_RPC", "1")
	t.Setenv("QM_TEST_PI_MODE", "rpc")
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	if p, err := c.Ping(); err != nil || p.can(piModeSteer) || len(p.Capabilities) != 0 {
		t.Fatalf("ping = %+v, %v", p, err)
	}
	if _, err := c.Steer("unfenced"); err == nil || !strings.Contains(err.Error(), "supervisor admission") {
		t.Fatalf("steer: %v", err)
	}
}

// tell --urgency interrupt to a local pi worker running the real extension:
// it steers the running turn only when the sender passes the steer check,
// leaving a note first; otherwise it goes next_turn, tell says why, and the
// ticker delivers it as a prompt at rest without steering. A worker already
// at rest takes it as its next turn, with nothing to steer and no check.
func TestMsgSteerSocket(t *testing.T) {
	notAfter := msgGrantExpiry.Format(time.RFC3339)
	start := func(t *testing.T, idle bool) (*msgFixture, *harness) {
		f := newMsgFixture(t)
		f.piWorker("working")
		h := startHarness(t, "b-1") // its state directory is the message store's
		h.send(fmt.Sprintf("idle %v", idle))
		h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && v == idle })
		return f, h
	}
	user := func(m map[string]any) bool { return m["user"] != nil }

	t.Run("passes", func(t *testing.T) {
		f, h := start(t, false)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "steered b-1's running turn with msg-") || !strings.HasSuffix(out, " over its control socket\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		m := f.only()
		got, _ := h.next(user)
		if got["deliverAs"] != "steer" || !strings.HasPrefix(got["user"].(string), "[quartermaster "+m.ID+" from coordinator;") || !strings.Contains(got["user"].(string), "approves nothing]\n"+msgRelayText) {
			t.Fatalf("pi got %v", got)
		}
		if m.State != messageDelivered || m.Transport != messageViaSocketSteer || m.QueuedInAgent || m.Degraded != "" || m.Attempt != nil {
			t.Fatalf("record = %+v", m)
		}
		if !slices.Equal(f.checks, []string{"b-1 steer coordinator"}) || len(f.notes) != 1 ||
			!strings.HasPrefix(f.notes[0], "b-1 AUTO: [coordinator L3 C3] pi control-socket steer attempt "+m.ID+" by coordinator; text hash ") ||
			strings.Contains(f.notes[0], msgRelayText) {
			t.Fatalf("checks %q, notes %q", f.checks, f.notes)
		}
		if j := f.getJSON(m.ID); j["state"] != messageDelivered || j["transport"] != messageViaSocketSteer {
			t.Fatalf("message get --json = %v", j)
		}
	})

	t.Run("fails", func(t *testing.T) {
		f, h := start(t, false)
		f.enforceErr = fmt.Errorf("%w: steer (class 3) is above b-1's level 2", errNotAutonomous)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		first, second, _ := strings.Cut(out, "\n")
		if err != nil || !strings.HasPrefix(first, "not interrupting: the steer autonomy check (quartermaster autonomy check b-1 --action steer) did not pass for coordinator: not autonomous") ||
			!strings.HasSuffix(first, "; it goes next_turn instead") || !strings.HasPrefix(second, "held: b-1 is working; msg-") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if m := f.only(); m.State != messageQueued || m.Degraded == "" || len(f.notes) != 0 {
			t.Fatalf("record %+v, notes %q", m, f.notes)
		}
		// At rest the ticker delivers it as a prompt, and never steers.
		h.send("idle true")
		if _, seen := h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && v }); len(seen) != 0 {
			t.Fatalf("pi got something while busy: %v", seen)
		}
		f.now = f.now.Add(10 * time.Minute)
		f.tick()
		got, _ := h.next(user)
		if got["deliverAs"] != nil || !strings.Contains(got["user"].(string), msgRelayText) || len(f.checks) != 1 {
			t.Fatalf("pi got %v, checks %q", got, f.checks)
		}
		if m := f.only(); m.State != messageDelivered || m.Transport != messageViaSocket {
			t.Fatalf("record = %+v", m)
		}
	})

	t.Run("fails, no deadline", func(t *testing.T) {
		f, h := start(t, false)
		f.enforceErr = errNotAutonomous
		out, err := f.tell(messageSendOpts{Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: ") || !strings.Contains(out, "\ndelivered msg-") || !strings.HasSuffix(out, " over its control socket, queued behind its running turn\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if got, _ := h.next(user); got["deliverAs"] != "followUp" {
			t.Fatalf("pi got %v", got)
		}
		if m := f.only(); m.State != messageDelivered || m.Transport != messageViaSocket || !m.QueuedInAgent {
			t.Fatalf("record = %+v", m)
		}
	})

	t.Run("at rest", func(t *testing.T) {
		f, h := start(t, true)
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "delivered msg-") || !strings.HasSuffix(out, " to b-1 over its control socket\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if got, _ := h.next(user); got["deliverAs"] != nil {
			t.Fatalf("pi got %v", got)
		}
		if len(f.checks) != 0 || len(f.notes) != 0 || f.only().Transport != messageViaSocket {
			t.Fatalf("checks %q, notes %q, record %+v", f.checks, f.notes, f.only())
		}
	})
}

// steerPiWorker is a local pi worker's control socket that offers the steer
// capability, for what the real extension can't be made to do on cue: turn
// idle between the probe and the steer, or never answer the steer.
type steerPiWorker struct {
	mu      sync.Mutex
	steer   string // what a steer gets: "refuse" (it came to rest), "hangup" (no reply)
	prompts []piRequest
}

func startSteerPiWorker(t *testing.T, name, steer string) *steerPiWorker {
	t.Helper()
	if err := os.MkdirAll(piControlDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", piControlSocket(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if err := os.WriteFile(piControlSocket(name)+".token", []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &steerPiWorker{steer: steer}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go w.serve(conn)
		}
	}()
	return w
}

func (w *steerPiWorker) serve(conn net.Conn) {
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req piRequest
	_ = json.Unmarshal(line, &req)
	w.mu.Lock()
	res := map[string]any{"ok": true}
	switch req.Op {
	case "ping":
		res["idle"], res["capabilities"] = false, []string{piModeSteer}
	case "prompt":
		w.prompts = append(w.prompts, req)
		switch {
		case req.Mode != piModeSteer:
			res["queued"] = false // it came to rest
		case w.steer == "hangup":
			w.mu.Unlock()
			return
		default:
			res = map[string]any{"ok": false, "error": "not running a turn, so nothing to steer; nothing was sent"}
		}
	}
	w.mu.Unlock()
	b, _ := json.Marshal(res)
	_, _ = conn.Write(append(b, '\n'))
}

func (w *steerPiWorker) modes() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range w.prompts {
		out = append(out, "prompt:"+p.Mode)
	}
	return out
}

// Without the capability, or when the steer can't go, nothing is steered:
// tell says why and the message goes next_turn. A steer that gets no reply
// may have gone in, so it is never sent again.
func TestMsgSteerSocketDegrades(t *testing.T) {
	notAfter := msgGrantExpiry.Format(time.RFC3339)

	t.Run("no capability", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		w := startFakePiWorker(t, "b-1", false) // an extension from before steer: its ping lists nothing
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: b-1's pi session runs an older quartermaster extension, which cannot be steered over its control socket until the session reloads it; it goes next_turn instead\nheld: b-1 is working; msg-") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if len(f.checks) != 0 || len(f.notes) != 0 || len(w.got()) != 0 || f.only().State != messageQueued {
			t.Fatalf("checks %q, notes %q, prompts %q, record %+v", f.checks, f.notes, w.got(), f.only())
		}
		// Without a deadline it goes in now, behind the running turn.
		out, err = f.tell(messageSendOpts{Text: "and then this", Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: b-1's pi session runs an older") || !strings.HasSuffix(out, ", queued behind its running turn\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if got := w.got(); len(got) != 1 || !strings.HasSuffix(got[0], "\nand then this") || len(f.checks) != 0 {
			t.Fatalf("prompts %q, checks %q", got, f.checks)
		}
	})

	t.Run("not in progress", func(t *testing.T) {
		f := newMsgFixture(t)
		f.bead.Status = "blocked"
		f.piWorker("working")
		w := startSteerPiWorker(t, "b-1", "refuse")
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: steering needs an in_progress bead and b-1 is blocked; it goes next_turn instead\nheld: ") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if len(f.checks) != 0 || len(w.modes()) != 0 {
			t.Fatalf("checks %q, prompts %q", f.checks, w.modes())
		}
	})

	t.Run("came to rest", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		w := startSteerPiWorker(t, "b-1", "refuse")
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: the steer was not sent: b-1.sock: not running a turn, so nothing to steer; nothing was sent; it goes next_turn instead\nheld: ") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if m := f.only(); m.State != messageQueued || m.Attempt != nil || len(f.notes) != 1 || !slices.Equal(w.modes(), []string{"prompt:steer"}) {
			t.Fatalf("record %+v, notes %q, prompts %q", m, f.notes, w.modes())
		}
		// Without a deadline it goes in now as a prompt.
		out, err = f.tell(messageSendOpts{Text: "and then this", Urgency: messageInterrupt})
		if err != nil || !strings.HasPrefix(out, "not interrupting: the steer was not sent: ") || !strings.Contains(out, "\ndelivered msg-") || !strings.HasSuffix(out, " to b-1 over its control socket\n") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		if got := w.modes(); !slices.Equal(got, []string{"prompt:steer", "prompt:steer", "prompt:"}) {
			t.Fatalf("prompts %q", got)
		}
	})

	t.Run("no reply", func(t *testing.T) {
		f := newMsgFixture(t)
		f.piWorker("working")
		w := startSteerPiWorker(t, "b-1", "hangup")
		out, err := f.tell(messageSendOpts{NotAfter: notAfter, Urgency: messageInterrupt})
		if exitCode(err) != 1 || !strings.HasPrefix(out, "delivery unknown: msg-") || !strings.Contains(out, "so it is never sent again") {
			t.Fatalf("tell: %q, %v", out, err)
		}
		m := f.only()
		if m.State != messageDeliveryUnknown || m.Transport != messageViaSocketSteer || m.Attempt != nil {
			t.Fatalf("record = %+v", m)
		}
		// Never sent again, at rest or otherwise.
		f.now = f.now.Add(10 * time.Minute)
		f.tick()
		if got := w.modes(); !slices.Equal(got, []string{"prompt:steer"}) {
			t.Fatalf("prompts %q", got)
		}
	})
}
