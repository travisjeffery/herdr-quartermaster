package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// activity_hooks.go wires a harness's hooks to `quartermaster activity emit`:
// dispatch merges them into a Claude Code worker's worktree-local
// .claude/settings.local.json (git-ignored through the worktree's
// info/exclude), and `activity hooks --print` prints the same configuration
// for the operator to install globally.

// claudeActivityHookEvents are the Claude Code hook events wired to emit.
// The tool events take a matcher; the rest take none.
var claudeActivityHookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Notification", "Stop", "SessionEnd",
}

const (
	claudeSettingsLocalRel = ".claude/settings.local.json"
	activityEmitArgs       = "activity emit --harness"
	activityHookTimeoutSec = 5
)

// activityHookCommand is the shell command a hook runs.
func activityHookCommand(bin, harness string) string {
	return shellQuote(bin) + " " + activityEmitArgs + " " + harness
}

// isActivityHookCommand reports whether a hook command is one of ours, from
// any binary path, so a re-merge replaces it instead of adding another.
func isActivityHookCommand(cmd string) bool {
	return strings.Contains(cmd, " "+activityEmitArgs+" ")
}

// claudeActivityHooks is the "hooks" settings object wiring every event.
func claudeActivityHooks(bin string) map[string]any {
	hooks := map[string]any{}
	for _, ev := range claudeActivityHookEvents {
		group := map[string]any{
			"hooks": []any{map[string]any{
				"type":    "command",
				"command": activityHookCommand(bin, "claude"),
				"timeout": activityHookTimeoutSec,
			}},
		}
		if ev == "PreToolUse" || ev == "PostToolUse" {
			group["matcher"] = "*"
		}
		hooks[ev] = []any{group}
	}
	return hooks
}

// mergeClaudeActivityHooks merges our hooks into a Claude Code settings
// document, keeping every other key and every other hook. Our earlier
// entries (any binary path) are replaced, so merging twice is a no-op. A
// document that isn't a JSON object is refused rather than overwritten.
func mergeClaudeActivityHooks(existing []byte, bin string) ([]byte, error) {
	doc := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &doc); err != nil {
			return nil, fmt.Errorf("existing settings are not a JSON object: %w", err)
		}
		if doc == nil {
			doc = map[string]any{}
		}
	}
	hooks, _ := doc["hooks"].(map[string]any)
	if hooks == nil {
		if _, present := doc["hooks"]; present {
			return nil, errors.New(`existing settings "hooks" is not an object`)
		}
		hooks = map[string]any{}
	}
	ours := claudeActivityHooks(bin)
	for _, ev := range claudeActivityHookEvents {
		var kept []any
		if groups, ok := hooks[ev].([]any); ok {
			for _, g := range groups {
				if gm, ok := g.(map[string]any); ok {
					if inner, ok := gm["hooks"].([]any); ok {
						var rest []any
						for _, h := range inner {
							if hm, ok := h.(map[string]any); ok {
								if c, _ := hm["command"].(string); isActivityHookCommand(c) {
									continue
								}
							}
							rest = append(rest, h)
						}
						if len(rest) == 0 {
							continue
						}
						gm["hooks"] = rest
					}
				}
				kept = append(kept, g)
			}
		}
		hooks[ev] = append(kept, ours[ev].([]any)...)
	}
	doc["hooks"] = hooks
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// installClaudeActivityHooks merges the hooks into dir's
// .claude/settings.local.json and, in a git checkout, adds that path to the
// checkout's info/exclude so it never shows up as a change. It never
// creates dir itself.
func installClaudeActivityHooks(dir, bin string) error {
	if dir == "" || bin == "" {
		return errors.New("no worker directory or binary")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("worker directory %s: not found", dir)
	}
	path := filepath.Join(dir, claudeSettingsLocalRel)
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	merged, err := mergeClaudeActivityHooks(existing, bin)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !bytes.Equal(merged, existing) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := writeAtomicMode(path, merged, 0o600); err != nil {
			return err
		}
	}
	return excludeFromGit(dir, claudeSettingsLocalRel)
}

// excludeFromGit adds rel to the info/exclude git uses for dir's checkout
// (a linked worktree resolves it through its common dir), once. Outside a
// git checkout it does nothing.
func excludeFromGit(dir, rel string) error {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude").Output()
	if err != nil {
		return nil // not a git checkout
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return nil
	}
	pattern := "/" + strings.TrimPrefix(filepath.ToSlash(rel), "/")
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for line := range strings.Lines(string(raw)) {
		if l := strings.TrimSpace(line); l == pattern || l == strings.TrimPrefix(pattern, "/") {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	prefix := ""
	if len(raw) > 0 && !bytes.HasSuffix(raw, []byte("\n")) {
		prefix = "\n"
	}
	_, err = fmt.Fprintf(f, "%s%s\n", prefix, pattern)
	return errors.Join(err, f.Close())
}

// activityHookBinary is the quartermaster path a hook runs: the stable
// ~/.local/bin link configure makes, else this binary.
var activityHookBinary = shimBinary

// installWorkerActivityHooks wires a local Claude Code worker's hooks before
// it starts. Failure never fails a dispatch: the worker still runs, only
// without its activity feed, and the reason lands in the emit log.
// QUARTERMASTER_ACTIVITY_HOOKS=0 turns it off.
var installWorkerActivityHooks = func(dir string) {
	if v := strings.TrimSpace(os.Getenv("QUARTERMASTER_ACTIVITY_HOOKS")); v == "0" || strings.EqualFold(v, "false") {
		return
	}
	bin, err := activityHookBinary()
	if err == nil {
		err = installClaudeActivityHooks(dir, bin)
	}
	if err != nil {
		activityEmitLog("", "install worker hooks: "+err.Error())
	}
}

func activityHooksCmd(stdout io.Writer, args []string) error {
	print, harness := false, "claude"
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--print":
			print = true
		case a == "--harness" && i+1 < len(args):
			harness = args[i+1]
			i++
		case strings.HasPrefix(a, "--harness="):
			harness = strings.TrimPrefix(a, "--harness=")
		default:
			return fmt.Errorf("unknown activity hooks flag %q\n\n%s", a, activityUsage)
		}
	}
	if !print {
		return fmt.Errorf("usage: quartermaster activity hooks --print [--harness claude|codex]")
	}
	bin, err := activityHookBinary()
	if err != nil {
		return err
	}
	switch harness {
	case "claude":
		out, err := json.MarshalIndent(map[string]any{"hooks": claudeActivityHooks(bin)}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "%s\n", out)
		return err
	case "codex":
		argv, _ := json.Marshal([]string{bin, "activity", "emit", "--harness", "codex"})
		_, err := fmt.Fprintf(stdout, "# ~/.codex/config.toml (top level; replaces any existing notify)\nnotify = %s\n", argv)
		return err
	}
	return fmt.Errorf("--harness %q: want claude or codex", harness)
}
