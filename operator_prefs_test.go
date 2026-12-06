package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setupOperatorPrefsTestDirs(t *testing.T) (stateDirPath, cfgDirPath, repoDirPath string) {
	t.Helper()
	stateDirPath = t.TempDir()
	cfgDirPath = t.TempDir()
	repoDirPath = t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDirPath)
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDirPath)
	return stateDirPath, cfgDirPath, repoDirPath
}

func parseContextDegradedJSON(t *testing.T, raw string) []contextDegradedSource {
	t.Helper()
	var doc struct {
		DegradedSources []contextDegradedSource `json:"degraded_sources"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("unmarshal context json: %v\n%s", err, raw)
	}
	return doc.DegradedSources
}

func findDegradedSource(items []contextDegradedSource, name string) (contextDegradedSource, bool) {
	for _, it := range items {
		if it.Source == name {
			return it, true
		}
	}
	return contextDegradedSource{}, false
}

func TestOperatorPrefsFreshReloadAndCoordinatorGuideSync(t *testing.T) {
	_, cfgDir, repoDir := setupOperatorPrefsTestDirs(t)
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(cfgPath, fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Rule alpha.\"]\n", strconv.Quote(repoDir)))
	writeFile(instrPath, "Always verify tests before pushing.\n")

	p1, err := reloadOperatorPrefsForRun(t0, operatorPrefsLoadOpts{RequireConfig: true, SyncCoordinatorDir: true})
	if err != nil {
		t.Fatalf("initial reload failed: %v", err)
	}
	if !p1.HasConfig || !p1.HasInstructions || p1.Hash == "" {
		t.Fatalf("unexpected initial snapshot: %+v", p1)
	}
	if !slices.Equal(p1.CoordinatorRules, []string{"Rule alpha."}) {
		t.Fatalf("initial rules = %v, want [Rule alpha.]", p1.CoordinatorRules)
	}
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		b, err := os.ReadFile(filepath.Join(coordinatorHome(), f))
		if err != nil || !strings.Contains(string(b), "Rule alpha.") {
			t.Fatalf("%s missing Rule alpha: err=%v", f, err)
		}
	}
	block1 := formatOperatorPrefsForTurn(p1)
	if !strings.Contains(block1, p1.ShortHash()) || !strings.Contains(block1, "Rule alpha.") || !strings.Contains(block1, "Always verify tests before pushing.") {
		t.Fatalf("unexpected turn block 1:\n%s", block1)
	}

	// Update config.toml and instructions.md on disk — next reload must reflect changes immediately.
	t1 := t0.Add(time.Minute)
	writeFile(cfgPath, fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Rule beta.\", \"Rule gamma.\"]\n", strconv.Quote(repoDir)))
	writeFile(instrPath, "Use neutral branch names.\n")

	p2, err := reloadOperatorPrefsForRun(t1, operatorPrefsLoadOpts{RequireConfig: true, SyncCoordinatorDir: true})
	if err != nil {
		t.Fatalf("second reload failed: %v", err)
	}
	if p2.Hash == p1.Hash {
		t.Fatalf("expected hash to change on disk edit; both %s", p2.Hash)
	}
	if !slices.Equal(p2.CoordinatorRules, []string{"Rule beta.", "Rule gamma."}) {
		t.Fatalf("second rules = %v", p2.CoordinatorRules)
	}
	agentsBytes, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md"))
	if err != nil || strings.Contains(string(agentsBytes), "Rule alpha.") || !strings.Contains(string(agentsBytes), "Rule beta.") {
		t.Fatalf("AGENTS.md not refreshed cleanly: err=%v", err)
	}

	// Clearing coordinator_rules explicitly emits "(none)" so earlier turns are superseded.
	writeFile(cfgPath, fmt.Sprintf("repo = %s\ncoordinator_rules = []\n", strconv.Quote(repoDir)))
	p3, err := reloadOperatorPrefsForRun(t1.Add(time.Minute), operatorPrefsLoadOpts{RequireConfig: true, SyncCoordinatorDir: true})
	if err != nil {
		t.Fatalf("third reload failed: %v", err)
	}
	block3 := formatOperatorPrefsForTurn(p3)
	if !strings.Contains(block3, "Coordinator rules: (none)") {
		t.Fatalf("cleared rules block should explicitly report (none):\n%s", block3)
	}
}

func TestOperatorPrefsFailClosedAndDegradedSources(t *testing.T) {
	stateDirPath, cfgDir, repoDir := setupOperatorPrefsTestDirs(t)
	t0 := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")

	// Start healthy so last_ok_at is populated.
	validCfg := fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Stay safe.\"]\n", strconv.Quote(repoDir))
	if err := os.WriteFile(cfgPath, []byte(validCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadOperatorPrefsForRun(t0, operatorPrefsLoadOpts{RequireConfig: true}); err != nil {
		t.Fatalf("initial healthy load failed: %v", err)
	}

	assertDegraded := func(t *testing.T, at time.Time, wantErrTarget error, forbiddenSecret string) {
		t.Helper()
		_, err := reloadOperatorPrefsForRun(at, operatorPrefsLoadOpts{RequireConfig: true})
		if err == nil {
			t.Fatal("expected fail-closed error, got nil")
		}
		if wantErrTarget != nil && !errors.Is(err, wantErrTarget) {
			t.Fatalf("err = %v, want errors.Is(_, %v)", err, wantErrTarget)
		}
		ctxCfg := defaultConfig()
		ctxCfg.Forge = forgeNone
		ctxCfg.Tracker = trackerNone
		rawJSON, rerr := renderContextWith(ctxCfg, nil, nil, nil, nil, TickerState{}, nil, at, ContextOptions{JSON: true})
		if rerr != nil {
			t.Fatalf("renderContextWith JSON: %v", rerr)
		}
		items := parseContextDegradedJSON(t, rawJSON)
		entry, ok := findDegradedSource(items, SourceOperatorPrefs)
		if !ok {
			t.Fatalf("expected %s in degraded_sources, got %+v", SourceOperatorPrefs, items)
		}
		if entry.State != SourceStateDegraded || !entry.BookmarkFrozen {
			t.Fatalf("unexpected degraded entry: %+v", entry)
		}
		if entry.LastOKAt == nil || !entry.LastOKAt.Equal(t0) {
			t.Fatalf("expected preserved last_ok_at=%s, got %+v", t0, entry.LastOKAt)
		}
		if forbiddenSecret != "" && (strings.Contains(entry.LastError, forbiddenSecret) || strings.Contains(rawJSON, forbiddenSecret)) {
			t.Fatalf("degraded_sources leaked secret %q: %s", forbiddenSecret, rawJSON)
		}
		ctxText := renderContext(ctxCfg, nil, nil, nil, nil, TickerState{}, nil, at)
		if !strings.Contains(ctxText, "## Degraded sources") || !strings.Contains(ctxText, SourceOperatorPrefs) {
			t.Fatalf("context text missing degraded operator_preferences:\n%s", ctxText)
		}
	}

	t.Run("malformed TOML fails closed and redacts secrets", func(t *testing.T) {
		bad := "repo = \"/r\"\ncoordinator_rules = [\"ghp_SuperSecretToken9876543210abcdef\n"
		if err := os.WriteFile(cfgPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(time.Minute), errOperatorPrefsMalformed, "ghp_SuperSecretToken9876543210abcdef")
	})

	t.Run("invalid config schema fails closed", func(t *testing.T) {
		bad := fmt.Sprintf("repo = %s\n[autonomy]\nlevel = 99\n", strconv.Quote(repoDir))
		if err := os.WriteFile(cfgPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(2*time.Minute), errOperatorPrefsMalformed, "")
	})

	t.Run("unreadable config.toml fails closed", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, []byte(validCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if os.Geteuid() != 0 {
			if err := os.Chmod(cfgPath, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })
			assertDegraded(t, t0.Add(3*time.Minute), errOperatorPrefsUnavailable, "")
			if err := os.Chmod(cfgPath, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("broken symlink fails closed", func(t *testing.T) {
		_ = os.Remove(cfgPath)
		if err := os.Symlink(filepath.Join(cfgDir, "missing-target.toml"), cfgPath); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(4*time.Minute), errOperatorPrefsUnavailable, "")
		_ = os.Remove(cfgPath)
	})

	t.Run("symlink into agent-writable stateDir fails closed", func(t *testing.T) {
		stateCfg := filepath.Join(stateDirPath, "forged-config.toml")
		if err := os.WriteFile(stateCfg, []byte(validCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cfgPath)
		if err := os.Symlink(stateCfg, cfgPath); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(5*time.Minute), errOperatorPrefsMalformed, "")
		_ = os.Remove(cfgPath)
	})

	t.Run("missing config.toml when required fails closed", func(t *testing.T) {
		_ = os.Remove(cfgPath)
		assertDegraded(t, t0.Add(6*time.Minute), errOperatorPrefsUnavailable, "")
	})

	t.Run("corrupt instructions.md fails closed", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, []byte(validCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(instrPath, []byte{0xff, 0xfe, 0x00, 'a'}, 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(7*time.Minute), errOperatorPrefsMalformed, "")
		_ = os.Remove(instrPath)
	})

	t.Run("zero-byte config.toml fails closed", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(8*time.Minute), errOperatorPrefsMalformed, "")
	})

	t.Run("whitespace or comment-only config.toml fails closed", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, []byte("  # comment only\n\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(8*time.Minute+30*time.Second), errOperatorPrefsMalformed, "")
	})

	t.Run("config.toml missing required repo fails closed", func(t *testing.T) {
		if err := os.WriteFile(cfgPath, []byte("coordinator_rules = [\"Only rules, no repo.\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertDegraded(t, t0.Add(9*time.Minute), errOperatorPrefsMalformed, "")
	})

	// Recovery clears degraded_sources cleanly.
	tRecover := t0.Add(10 * time.Minute)
	if err := os.WriteFile(cfgPath, []byte(validCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadOperatorPrefsForRun(tRecover, operatorPrefsLoadOpts{RequireConfig: true}); err != nil {
		t.Fatalf("recovery reload failed: %v", err)
	}
	ctxCfg := defaultConfig()
	ctxCfg.Forge = forgeNone
	ctxCfg.Tracker = trackerNone
	rawAfter, err := renderContextWith(ctxCfg, nil, nil, nil, nil, TickerState{}, nil, tRecover, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith after recovery: %v", err)
	}
	if items := parseContextDegradedJSON(t, rawAfter); len(items) != 0 {
		t.Fatalf("expected degraded_sources cleared after recovery, got %+v", items)
	}
}

func TestOperatorPrefsDirectWriteRefused(t *testing.T) {
	_, cfgDir, repoDir := setupOperatorPrefsTestDirs(t)
	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")

	origCfg := fmt.Sprintf("# Operator header comment\nrepo = %s\noperator = \"alice\"\ncoordinator_rules = [\"Existing rule.\"]\n\n[autonomy]\nlevel = 4\n", strconv.Quote(repoDir))
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	origInstr := "Initial instruction.\n"
	if err := os.WriteFile(instrPath, []byte(origInstr), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Repo = repoDir
	cfg.Operator = "alice"

	// A symlink inside agent-writable stateDir pointing to config.toml is still recognized as operator-owned and refused.
	sneakyLink := filepath.Join(t.TempDir(), "sneaky-config.toml")
	if err := os.Symlink(cfgPath, sneakyLink); err != nil {
		t.Fatal(err)
	}
	if !isOperatorConfigPath(sneakyLink) {
		t.Fatal("expected symlink pointing to config.toml to be detected as operator config path")
	}
	if err := guardOperatorPrefWrite(cfg, sneakyLink, "coordinator", false); !errors.Is(err, errOperatorPrefsReadOnly) {
		t.Fatalf("guardOperatorPrefWrite on symlink = %v, want errOperatorPrefsReadOnly", err)
	}

	// Non-operator actors are strictly refused direct writes to config.toml or instructions.md.
	for _, actor := range []string{"", "coordinator", "worker", "pi"} {
		if err := guardOperatorPrefWrite(cfg, cfgPath, actor, false); !errors.Is(err, errOperatorPrefsReadOnly) || !errors.Is(err, errNotAutonomous) {
			t.Fatalf("guardOperatorPrefWrite(%q, config.toml) = %v, want read-only + not-autonomous", actor, err)
		}
		if err := guardOperatorPrefWrite(cfg, instrPath, actor, false); !errors.Is(err, errOperatorPrefsReadOnly) {
			t.Fatalf("guardOperatorPrefWrite(%q, instructions.md) = %v, want read-only", actor, err)
		}
		if _, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
			Target: operatorPrefTargetRules,
			Op:     operatorPrefOpAdd,
			Rule:   "Sneaky agent rule",
		}, actor, false); !errors.Is(err, errOperatorPrefsReadOnly) || !errors.Is(err, errNotAutonomous) {
			t.Fatalf("applyOperatorPrefConfig(%q) = %v, want read-only + not-autonomous", actor, err)
		}
	}

	// Layer 2 is refused even when supplying the operator's own name.
	if _, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
		Target: operatorPrefTargetRules,
		Op:     operatorPrefOpAdd,
		Rule:   "Layer 2 forged rule",
	}, "alice", true); !errors.Is(err, errOperatorPrefsReadOnly) || !errors.Is(err, errNotAutonomous) {
		t.Fatalf("Layer 2 applyOperatorPrefConfig = %v, want read-only + not-autonomous", err)
	}

	// Disallowed targets (e.g. autonomy thresholds) are always rejected.
	if _, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
		Target: "autonomy",
		Op:     operatorPrefOpAdd,
		Rule:   "level = 9",
	}, "alice", false); err == nil {
		t.Fatal("expected unsupported target autonomy to fail")
	}

	// Verify neither file changed after all refused attempts.
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Fatalf("config.toml mutated after refused writes:\n%s", got)
	}
	if got, _ := os.ReadFile(instrPath); string(got) != origInstr {
		t.Fatalf("instructions.md mutated after refused writes:\n%s", got)
	}

	// Explicit operator approval succeeds and preserves comments, [autonomy], and mode.
	already, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
		Target: operatorPrefTargetRules,
		Op:     operatorPrefOpAdd,
		Rule:   "New approved rule.",
	}, "alice", false)
	if err != nil || already {
		t.Fatalf("operator add failed: already=%v err=%v", already, err)
	}
	gotCfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotCfgBytes), "# Operator header comment") || !strings.Contains(string(gotCfgBytes), "[autonomy]\nlevel = 4") {
		t.Fatalf("surgical update lost comments or [autonomy]:\n%s", gotCfgBytes)
	}
	reloaded, err := loadOperatorPrefsFromDir(cfgDir, time.Now(), operatorPrefsLoadOpts{RequireConfig: true})
	if err != nil {
		t.Fatalf("reload after operator apply failed: %v", err)
	}
	if !slices.Equal(reloaded.CoordinatorRules, []string{"Existing rule.", "New approved rule."}) {
		t.Fatalf("reloaded rules = %v", reloaded.CoordinatorRules)
	}

	// Idempotent re-add reports already=true.
	if already, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
		Target: operatorPrefTargetRules,
		Op:     operatorPrefOpAdd,
		Rule:   "New approved rule.",
	}, "alice", false); err != nil || !already {
		t.Fatalf("idempotent re-add: already=%v err=%v", already, err)
	}

	// Operator remove removes only the named rule.
	if already, err := applyOperatorPrefConfig(cfg, cfgPath, OperatorPrefChange{
		Target: operatorPrefTargetRules,
		Op:     operatorPrefOpRemove,
		Rule:   "Existing rule.",
	}, "alice", false); err != nil || already {
		t.Fatalf("operator remove failed: already=%v err=%v", already, err)
	}
	reloaded, err = loadOperatorPrefsFromDir(cfgDir, time.Now(), operatorPrefsLoadOpts{RequireConfig: true})
	if err != nil || !slices.Equal(reloaded.CoordinatorRules, []string{"New approved rule."}) {
		t.Fatalf("reloaded after remove = %v, err=%v", reloaded.CoordinatorRules, err)
	}

	// Inserting coordinator_rules into a config.toml that starts directly with a
	// [table] header places it at top level before the table.
	tableFirstPath := filepath.Join(cfgDir, "table-first.toml")
	if err := os.WriteFile(tableFirstPath, []byte("[autonomy]\nlevel = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if already, err := applyOperatorPrefConfig(cfg, tableFirstPath, OperatorPrefChange{
		Target: operatorPrefTargetRules,
		Op:     operatorPrefOpAdd,
		Rule:   "Top-level rule before table.",
	}, "alice", false); err != nil || already {
		t.Fatalf("insert before table failed: already=%v err=%v", already, err)
	}
	rawTableFirst, err := os.ReadFile(tableFirstPath)
	if err != nil {
		t.Fatal(err)
	}
	parsedTableFirst, err := decodeAndValidateOperatorConfig(rawTableFirst, tableFirstPath)
	if err != nil || !slices.Equal(parsedTableFirst.CoordinatorRules, []string{"Top-level rule before table."}) || parsedTableFirst.Autonomy.Level != 3 {
		t.Fatalf("table-first round-trip failed: cfg=%+v err=%v\n%s", parsedTableFirst, err, rawTableFirst)
	}
}

func TestPiCoordinatorOperatorPrefsReloadAndFailClosed(t *testing.T) {
	ticker, coord, calls := coordinatorFixture(t, func(req piRequest) piResponse {
		return piResponse{OK: true, Session: req.Session, Ack: req.Through, Queued: req.Op == "inbox"}
	})
	cfgDir := t.TempDir()
	repoDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	writeCfg := func(body string) {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeCfg(fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Rule v1.\"]\n", strconv.Quote(repoDir)))

	ticker.cfg = defaultConfig()
	ticker.cfg.Repo = repoDir
	ticker.cfg.CoordinatorAgent = "pi"
	ticker.cfg.Nudge = true

	t1 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	c1 := fmt.Sprintf("%019d", t1.UnixNano())
	if err := writeEvent(Event{At: t1, Bead: "task-1", Kind: EventNeedsYou}); err != nil {
		t.Fatal(err)
	}
	writeCoordinatorReceipt(t, coord.Session.Value, c1)

	st := TickerState{}
	if got := ticker.nudgePiCoordinator(&st, coord, t1); got == nil {
		t.Fatal("expected healthy nudgePiCoordinator to succeed")
	}
	if !st.LastNudge.Equal(t1) {
		t.Fatalf("LastNudge = %v, want %v", st.LastNudge, t1)
	}
	if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || !strings.Contains(string(b), "Rule v1.") {
		t.Fatalf("AGENTS.md missing Rule v1: err=%v", err)
	}

	// Corrupt config.toml before the next coordinator wakeup: must fail closed,
	// freeze LastNudge, send zero socket calls, and report degraded_sources.
	t2 := t1.Add(time.Minute)
	c2 := fmt.Sprintf("%019d", t2.UnixNano())
	if err := writeEvent(Event{At: t2, Bead: "task-2", Kind: EventNeedsYou}); err != nil {
		t.Fatal(err)
	}
	writeCoordinatorReceipt(t, coord.Session.Value, c2)
	writeCfg("repo = \"/r\"\ncoordinator_rules = [\"broken\n")

	beforeCalls := len(*calls)
	if got := ticker.nudgePiCoordinator(&st, coord, t2); got != nil {
		t.Fatalf("expected nil status on corrupt config, got %+v", got)
	}
	if len(*calls) != beforeCalls {
		t.Fatalf("socket was called %d times despite corrupt operator prefs", len(*calls)-beforeCalls)
	}
	if !st.LastNudge.Equal(t1) {
		t.Fatalf("LastNudge advanced to %v while operator prefs corrupt; must remain frozen at %v", st.LastNudge, t1)
	}

	ctxCfg := defaultConfig()
	ctxCfg.Forge = forgeNone
	ctxCfg.Tracker = trackerNone
	rawJSON, err := renderContextWith(ctxCfg, nil, nil, nil, nil, st, nil, t2, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON: %v", err)
	}
	entry, ok := findDegradedSource(parseContextDegradedJSON(t, rawJSON), SourceOperatorPrefs)
	if !ok || entry.State != SourceStateDegraded || !entry.BookmarkFrozen {
		t.Fatalf("expected degraded frozen %s in context, got ok=%v entry=%+v", SourceOperatorPrefs, ok, entry)
	}

	// Missing config.toml when ticker.cfg.Repo is set also fails closed.
	_ = os.Remove(cfgPath)
	if got := ticker.nudgePiCoordinator(&st, coord, t2.Add(10*time.Second)); got != nil {
		t.Fatalf("expected nil status on missing config.toml, got %+v", got)
	}
	if len(*calls) != beforeCalls || !st.LastNudge.Equal(t1) {
		t.Fatalf("missing config.toml did not fail closed: calls=%d LastNudge=%v", len(*calls)-beforeCalls, st.LastNudge)
	}

	// Restore valid config.toml with Rule v2: reloads fresh, updates AGENTS.md,
	// clears degraded_sources, and delivers the held nudge cleanly.
	t3 := t2.Add(time.Minute)
	writeCfg(fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Rule v2.\"]\n", strconv.Quote(repoDir)))
	if got := ticker.nudgePiCoordinator(&st, coord, t3); got == nil {
		t.Fatal("expected nudgePiCoordinator to recover after config.toml fixed")
	}
	if !st.LastNudge.Equal(t2) {
		t.Fatalf("LastNudge after recovery = %v, want %v", st.LastNudge, t2)
	}
	if b, err := os.ReadFile(filepath.Join(coordinatorHome(), "AGENTS.md")); err != nil || !strings.Contains(string(b), "Rule v2.") || strings.Contains(string(b), "Rule v1.") {
		t.Fatalf("AGENTS.md not refreshed to Rule v2: err=%v", err)
	}
	rawAfter, err := renderContextWith(ctxCfg, nil, nil, nil, nil, st, nil, t3, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith after recovery: %v", err)
	}
	if items := parseContextDegradedJSON(t, rawAfter); len(items) != 0 {
		t.Fatalf("expected degraded_sources cleared after recovery, got %+v", items)
	}

	// Setting nudge = false in config.toml takes effect live on the next wakeup
	// without restarting the ticker.
	t4 := t3.Add(time.Minute)
	if err := writeEvent(Event{At: t4, Bead: "task-3", Kind: EventNeedsYou}); err != nil {
		t.Fatal(err)
	}
	writeCfg(fmt.Sprintf("repo = %s\nnudge = false\ncoordinator_rules = [\"Rule v2.\"]\n", strconv.Quote(repoDir)))
	callsBeforeNoNudge := len(*calls)
	if got := ticker.nudgePiCoordinator(&st, coord, t4); got != nil {
		t.Fatalf("expected nil status when config.toml disables nudge, got %+v", got)
	}
	if len(*calls) != callsBeforeNoNudge {
		t.Fatalf("socket was called %d times despite nudge = false in config.toml", len(*calls)-callsBeforeNoNudge)
	}
}

func TestPiCoordinatorFirstWakeupCorruptThenRemovedFailsClosed(t *testing.T) {
	ticker, coord, calls := coordinatorFixture(t, func(req piRequest) piResponse {
		return piResponse{OK: true, Session: req.Session, Ack: req.Through, Queued: req.Op == "inbox"}
	})
	cfgDir := t.TempDir()
	repoDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)

	cfgPath := filepath.Join(cfgDir, "config.toml")
	ticker.cfg = defaultConfig()
	ticker.cfg.Repo = repoDir
	ticker.cfg.CoordinatorAgent = "pi"
	ticker.cfg.Nudge = true

	t1 := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
	c1 := fmt.Sprintf("%019d", t1.UnixNano())
	if err := writeEvent(Event{At: t1, Bead: "task-1", Kind: EventNeedsYou}); err != nil {
		t.Fatal(err)
	}
	writeCoordinatorReceipt(t, coord.Session.Value, c1)

	// 1. Very first wakeup encounters corrupt config.toml (LastOKAt is nil).
	if err := os.WriteFile(cfgPath, []byte("repo = \"/r\"\ncoordinator_rules = [\"corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := TickerState{}
	if got := ticker.nudgePiCoordinator(&st, coord, t1); got != nil {
		t.Fatalf("expected nil on first-wakeup corrupt config, got %+v", got)
	}
	if len(*calls) != 0 || !st.LastNudge.IsZero() {
		t.Fatalf("first wakeup did not fail closed: calls=%d LastNudge=%v", len(*calls), st.LastNudge)
	}

	// 2. Remove config.toml before the second wakeup: must NOT erase
	//    operator_preferences degradation or nudge using stale t.cfg.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	t2 := t1.Add(time.Minute)
	if got := ticker.nudgePiCoordinator(&st, coord, t2); got != nil {
		t.Fatalf("expected nil after corrupt config.toml was removed, got %+v", got)
	}
	if len(*calls) != 0 || !st.LastNudge.IsZero() {
		t.Fatalf("removed config.toml after corrupt wakeup fell open: calls=%d LastNudge=%v", len(*calls), st.LastNudge)
	}
	h, ok, err := operatorPrefsDegradedStatus()
	if err != nil || !ok || h.State != SourceStateDegraded || !h.BookmarkFrozen || h.ConsecutiveFailures != 2 {
		t.Fatalf("source-health after corrupt->removed = (%+v, %v, %v), want degraded+frozen with 2 failures", h, ok, err)
	}
	ctxCfg := defaultConfig()
	ctxCfg.Forge = forgeNone
	ctxCfg.Tracker = trackerNone
	rawJSON, err := renderContextWith(ctxCfg, nil, nil, nil, nil, st, nil, t2, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith JSON: %v", err)
	}
	entry, found := findDegradedSource(parseContextDegradedJSON(t, rawJSON), SourceOperatorPrefs)
	if !found || entry.State != SourceStateDegraded || !entry.BookmarkFrozen {
		t.Fatalf("degraded_sources erased after corrupt->removed: found=%v entry=%+v", found, entry)
	}

	// 3. Restoring valid config.toml clears degradation and delivers the nudge.
	t3 := t2.Add(time.Minute)
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("repo = %s\ncoordinator_rules = [\"Recovered rule.\"]\n", strconv.Quote(repoDir))), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ticker.nudgePiCoordinator(&st, coord, t3); got == nil {
		t.Fatal("expected wakeup to recover after valid config.toml restored")
	}
	if !st.LastNudge.Equal(t1) {
		t.Fatalf("LastNudge after recovery = %v, want %v", st.LastNudge, t1)
	}
	rawAfter, err := renderContextWith(ctxCfg, nil, nil, nil, nil, st, nil, t3, ContextOptions{JSON: true})
	if err != nil {
		t.Fatalf("renderContextWith after recovery: %v", err)
	}
	if items := parseContextDegradedJSON(t, rawAfter); len(items) != 0 {
		t.Fatalf("expected degraded_sources empty after recovery, got %+v", items)
	}
}
