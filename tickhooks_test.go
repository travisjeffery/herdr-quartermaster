package main

import (
	"bytes"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// tickNoopFixture is the state directory a no-hook pass runs over, and
// tickNoopGolden is that directory after one Ticker.once. The golden was
// captured from the code before the tick-hook registry existed (set
// QM_UPDATE_TICK_GOLDEN=1 to recapture), so a pass with no hooks must leave
// the directory exactly as the pre-registry ticker did.
const (
	tickNoopFixture = "testdata/protocol/tick-noop/state"
	tickNoopGolden  = "testdata/protocol/tick-noop/golden"
)

// tickNoopNow is the fixed clock of the no-hook pass: after the fixture's
// message deadline and lease expiry, so a hook that expired either would
// change a file.
var tickNoopNow = time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

func copyStateTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// readStateTree is every regular file under root, by slash-separated relative path.
func readStateTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tickNoopPass runs one Ticker.once over a copy of the fixture state
// directory with every external tool faked, and returns the directory.
func tickNoopPass(t *testing.T) string {
	t.Helper()
	tk, st, _ := inboxTickerFixture(t)
	state := t.TempDir()
	copyStateTree(t, tickNoopFixture, state)
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","title":"Bump the example chart","status":"in_progress"},{"id":"task-two","title":"Apply the example stack","status":"needs_me","notes":"QUESTION: Apply the plan, or hold?\nOPTIONS:\n1. Apply\n2. Hold\nCLASS: 6 — apply to a dev stack"}]`)
	tk.now = func() time.Time { return tickNoopNow }
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	return state
}

// unregisterTickHook removes the hook named name, registered in a test.
func unregisterTickHook(name string) {
	tickHooksMu.Lock()
	defer tickHooksMu.Unlock()
	tickHooks = slices.DeleteFunc(tickHooks, func(x tickHook) bool { return x.Name == name })
}

// withNoTickHooks empties the hook registry for one test, so hooks other
// files register from init do not run in it.
func withNoTickHooks(t *testing.T) {
	t.Helper()
	tickHooksMu.Lock()
	saved := tickHooks
	tickHooks = nil
	tickHooksMu.Unlock()
	t.Cleanup(func() {
		tickHooksMu.Lock()
		tickHooks = saved
		tickHooksMu.Unlock()
	})
}

func TestTickHooksNoop(t *testing.T) {
	withNoTickHooks(t)
	state := tickNoopPass(t)
	got := readStateTree(t, state)
	if os.Getenv("QM_UPDATE_TICK_GOLDEN") == "1" {
		if err := os.RemoveAll(tickNoopGolden); err != nil {
			t.Fatal(err)
		}
		copyStateTree(t, state, tickNoopGolden)
		t.Logf("recaptured %s (%d files)", tickNoopGolden, len(got))
		return
	}
	want := readStateTree(t, tickNoopGolden)
	var names []string
	for name := range want {
		names = append(names, name)
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if strings.HasPrefix(name, "events/") {
			continue
		}
		w, inWant := want[name]
		g, inGot := got[name]
		switch {
		case !inGot:
			t.Errorf("%s: the pass removed it", name)
		case !inWant:
			t.Errorf("%s: the pass created it:\n%s", name, g)
		case !compatOldEqual(g, w):
			t.Errorf("%s changed:\n got: %s\nwant: %s", name, strings.TrimSpace(string(g)), strings.TrimSpace(string(w)))
		}
	}
	// With no tick hooks registered, the sequenced event log records only the
	// ticker's own notify event for task-two — zero hook-originated events.
	if evs, err := pollEventLog(EventPollRequest{Since: 0, Limit: 50}); err != nil {
		t.Fatalf("pollEventLog: %v", err)
	} else if len(evs.Events) != 1 || evs.Events[0].Kind != "notify.needs_me" || evs.Events[0].Subject.Task != "task-two" {
		t.Fatalf("no-hook event log = %+v, want single notify.needs_me for task-two", evs.Events)
	}
}

// Every registered hook runs exactly once per pass, with what the pass
// observed, and in registration order.
func TestTickHooksRunOncePerPass(t *testing.T) {
	withNoTickHooks(t)
	var order []string
	var seen []tickPass
	registerTickHook(tickHook{Name: "qmp-test.first", Run: func(_ Ticker, p tickPass) error {
		order = append(order, "first")
		seen = append(seen, p)
		return nil
	}})
	registerTickHook(tickHook{Name: "qmp-test.second", Run: func(Ticker, tickPass) error {
		order = append(order, "second")
		return nil
	}})
	tk, st, _ := inboxTickerFixture(t)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","status":"in_progress"}]`)
	tk.now = func() time.Time { return tickNoopNow }
	for range 2 {
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(order, []string{"first", "second", "first", "second"}) {
		t.Fatalf("hook runs = %q, want each once per pass in order", order)
	}
	p := seen[0]
	if !p.Now.Equal(tickNoopNow) || len(p.Threads) != 1 || p.Threads[0].Task.ID != "task-one" || len(p.AllTasks) != 1 {
		t.Fatalf("pass = %+v", p)
	}
	if names := registeredTickHooks(); len(names) != 2 || names[0].Name != "qmp-test.first" {
		t.Fatalf("registered = %+v", names)
	}
}

// A pass that could not read tasks runs no hook.
func TestTickHooksSkipFailedPass(t *testing.T) {
	withNoTickHooks(t)
	ran := 0
	registerTickHook(tickHook{Name: "qmp-test.count", Run: func(Ticker, tickPass) error { ran++; return nil }})
	tk, st, dir := inboxTickerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "tasks-stub"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := tk.once(st); err == nil {
		t.Fatal("gather failure hidden")
	}
	if ran != 0 {
		t.Fatalf("a hook ran on a failed pass")
	}
}

// A hook's error or panic is logged and stops neither the pass nor the
// hooks after it, and no hook can change what the others see.
func TestTickHooksIsolated(t *testing.T) {
	withNoTickHooks(t)
	var later []tickPass
	registerTickHook(tickHook{Name: "qmp-test.fails", Run: func(Ticker, tickPass) error { return errors.New("store unreadable") }})
	registerTickHook(tickHook{Name: "qmp-test.panics", Run: func(_ Ticker, p tickPass) error {
		p.Agents["intruder"] = Agent{Name: "intruder"}
		p.Threads[0].Task.ID = "rewritten"
		panic("nil record")
	}})
	registerTickHook(tickHook{Name: "qmp-test.after", Run: func(_ Ticker, p tickPass) error {
		later = append(later, p)
		return nil
	}})
	var logBuf bytes.Buffer
	tk := Ticker{log: log.New(&logBuf, "", 0)}
	threads := []Thread{{Task: Task{ID: "task-one"}}}
	agents := map[string]Agent{"task-one": {Name: "task-one"}}
	tk.runTickHooks(tickPass{Now: tickNoopNow, Threads: threads, Agents: agents})
	if len(later) != 1 {
		t.Fatalf("the hook after a failing one ran %d times", len(later))
	}
	if _, ok := later[0].Agents["intruder"]; ok || later[0].Threads[0].Task.ID != "task-one" {
		t.Fatalf("a hook's changes reached the next hook: %+v", later[0])
	}
	if _, ok := agents["intruder"]; ok || threads[0].Task.ID != "task-one" {
		t.Fatal("a hook's changes reached the pass")
	}
	got := logBuf.String()
	if !strings.Contains(got, "tick hook qmp-test.fails: store unreadable") || !strings.Contains(got, "tick hook qmp-test.panics: panic: nil record") {
		t.Fatalf("log = %q", got)
	}
}

func TestTickHooksRefuseBadRegistrations(t *testing.T) {
	withNoTickHooks(t)
	noop := func(Ticker, tickPass) error { return nil }
	mustPanic := func(name string, h tickHook) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: registered", name)
			}
		}()
		registerTickHook(h)
	}
	mustPanic("empty name", tickHook{Run: noop})
	mustPanic("bad name", tickHook{Name: "Has Space", Run: noop})
	mustPanic("nil run", tickHook{Name: "qmp-test.nil"})
	registerTickHook(tickHook{Name: "qmp-test.dup", Run: noop})
	mustPanic("duplicate", tickHook{Name: "qmp-test.dup", Run: noop})
	unregisterTickHook("qmp-test.dup")
	if len(registeredTickHooks()) != 0 {
		t.Fatal("unregister left the hook")
	}
}
