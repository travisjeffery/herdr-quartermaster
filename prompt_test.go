package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// screen is a pane capture from testdata/prompts.
func screen(t *testing.T, name string) string {
	t.Helper()
	return string(fixture(t, "prompts/"+name))
}

func labels(p ApprovalPrompt) []string {
	var out []string
	for _, o := range p.Options {
		out = append(out, o.Label)
	}
	return out
}

func TestParsePromptClaudeBash(t *testing.T) {
	p, ok := parsePrompt(screen(t, "claude-bash-4.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	if !p.Numbered || len(p.Options) != 4 || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if got := p.Options[1].Label; !strings.HasPrefix(got, "Yes, and don't ask again for mkdir") || !strings.HasSuffix(got, "/0123 4567/worktree") {
		t.Errorf("wrapped option 2 = %q", got)
	}
	if p.Options[3].Label != "No" {
		t.Errorf("option 4 = %q", p.Options[3].Label)
	}
	if p.Lines[0] != "Bash command" || p.Lines[len(p.Lines)-1] != "Do you want to proceed?" {
		t.Errorf("lines = %q", p.Lines)
	}
	if got := p.Summary(); got != "Bash command: Create out2 directory and touch hello.txt" {
		t.Errorf("summary = %q", got)
	}
	if !slices.Contains(p.Lines, "mkdir -p out2 && touch out2/hello.txt") {
		t.Errorf("command missing from %q", p.Lines)
	}
	if p.Countdown != "" || len(p.Hash) != 8 {
		t.Errorf("countdown %q hash %q", p.Countdown, p.Hash)
	}
}

func TestParsePromptClaudeWrite(t *testing.T) {
	p, ok := parsePrompt(screen(t, "claude-write-3.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	want := []string{"Yes", "Yes, and switch to accept edits (auto-approve file edits and common file commands) for this session (shift+tab)", "No"}
	if !slices.Equal(labels(p), want) {
		t.Errorf("options = %q", labels(p))
	}
	if got := p.Summary(); got != "Create file: notes2.md" {
		t.Errorf("summary = %q", got)
	}
}

func TestParsePromptAutoDeny(t *testing.T) {
	p, ok := parsePrompt(screen(t, "claude-autodeny.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	if p.Countdown != "1:42" {
		t.Errorf("countdown = %q", p.Countdown)
	}
	// The countdown ticks while the prompt stays the same one.
	plain, _ := parsePrompt(screen(t, "claude-bash-4.txt"))
	if p.Hash != plain.Hash {
		t.Errorf("countdown changed the hash: %s vs %s", p.Hash, plain.Hash)
	}
	if !strings.Contains(p.String(), "auto-deny in 1:42") {
		t.Errorf("String() = %q", p.String())
	}
}

func TestParsePromptTrust(t *testing.T) {
	p, ok := parsePrompt(screen(t, "claude-trust.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	if p.Numbered || !slices.Equal(labels(p), []string{"No, exit", "Yes, I trust this folder"}) || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if p.Lines[0] != "Accessing workspace:" {
		t.Errorf("lines = %q", p.Lines)
	}
	o, err := p.choose("yes")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.keys(o); !slices.Equal(got, []string{"down", "enter"}) {
		t.Errorf("keys = %q", got)
	}
}

func TestParsePromptAgyTrust(t *testing.T) {
	p, ok := parsePrompt(screen(t, "agy-trust.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	if p.Numbered || !slices.Equal(labels(p), []string{"Yes, I trust this folder", "No, exit"}) || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if p.Lines[0] != "Accessing workspace:" {
		t.Errorf("lines = %q", p.Lines)
	}
	for choice, want := range map[string][]string{"yes": {"enter"}, "no": {"down", "enter"}} {
		o, err := p.choose(choice)
		if err != nil {
			t.Errorf("choose(%q): %v", choice, err)
			continue
		}
		if got := p.keys(o); !slices.Equal(got, want) {
			t.Errorf("choose(%q) keys = %q, want %q", choice, got, want)
		}
	}
}

// keysFor is the keys answering p with choice.
func keysFor(t *testing.T, p ApprovalPrompt, choice string) []string {
	t.Helper()
	o, err := p.choose(choice)
	if err != nil {
		t.Fatalf("choose(%q): %v", choice, err)
	}
	return p.keys(o)
}

// The agy-* approval fixtures are agy 1.5.29 screens captured from a staged
// session (tool and conversation text made generic): a title above the rule
// that tops the prompt, a numbered menu, and a "↑/↓ Navigate · tab Amend"
// footer with neither esc nor enter in it.
func TestParsePromptAgyMCP(t *testing.T) {
	p, ok := parsePrompt(screen(t, "agy-mcp-6.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	want := []string{
		"Yes, allow tool call",
		"Yes, and always allow tool 'examples/inspect-widget-ids' in this conversation",
		"Yes, and always allow tool 'examples/inspect-widget-ids' (Persist to settings.json)",
		"No, deny tool call",
		"No, and always deny tool 'examples/inspect-widget-ids' in this conversation",
		"No, and always deny tool 'examples/inspect-widget-ids' (Persist to settings.json)",
	}
	if !p.Numbered || !slices.Equal(labels(p), want) {
		t.Fatalf("options = %q (numbered %v)", labels(p), p.Numbered)
	}
	for i, o := range p.Options {
		if o.Number != i+1 || o.Selected != (i == 0) {
			t.Errorf("option %d = %+v", i+1, o)
		}
	}
	// The title above the rule, not the conversation (an earlier MCP call
	// included) above it.
	if want := []string{"MCP", "examples/inspect-widget-ids", "Allow calling this tool?"}; !slices.Equal(p.Lines, want) {
		t.Errorf("lines = %q", p.Lines)
	}
	if got := p.Summary(); got != "MCP: examples/inspect-widget-ids" {
		t.Errorf("summary = %q", got)
	}
	if got, want := p.Choices(), "1 Yes, allow tool call · 2 Yes, and always allow tool… · 3 Yes, and always allow tool… · 4 No, deny tool call · 5 No, and always deny tool… · 6 No, and always deny tool…"; got != want {
		t.Errorf("choices = %q", got)
	}
	if p.Countdown != "" || len(p.Hash) != 8 {
		t.Errorf("countdown %q hash %q", p.Countdown, p.Hash)
	}
	// agy takes the digit alone, wherever the cursor is (staged: 4 declined
	// the call; 1 with the cursor on 2 allowed it once).
	for choice, want := range map[string][]string{"1": {"1"}, "4": {"4"}, "6": {"6"}, "yes, allow": {"1"}, "no, deny": {"4"}} {
		if got := keysFor(t, p, choice); !slices.Equal(got, want) {
			t.Errorf("choose(%q) keys = %q, want %q", choice, got, want)
		}
	}
	if _, err := p.choose("no"); err == nil {
		t.Error(`choose("no") picked one of three No options`)
	}
	if _, err := p.choose("7"); err == nil {
		t.Error("choose(7) succeeded on a six-option menu")
	}
}

func TestParsePromptAgyCommand(t *testing.T) {
	p, ok := parsePrompt(screen(t, "agy-command-4.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	want := []string{"Yes, run command", "Yes, and always allow in this conversation for commands that start with 'mkdir'", "Yes, and always allow for commands that start with 'mkdir' (Persist to settings.json)", "No, cancel"}
	if !p.Numbered || !slices.Equal(labels(p), want) || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if want := []string{"Command", "Requesting permission for:", "mkdir -p out2 && touch out2/hello.txt", "Run this command?"}; !slices.Equal(p.Lines, want) {
		t.Errorf("lines = %q", p.Lines)
	}
	// The command, not its lead-in.
	if got := p.Summary(); got != "Command: mkdir -p out2 && touch out2/hello.txt" {
		t.Errorf("summary = %q", got)
	}
	if got, want := p.Choices(), "1 Yes, run command · 2 Yes, and always allow in this conversation for… · 3 Yes, and always allow for commands that start… · 4 No, cancel"; got != want {
		t.Errorf("choices = %q", got)
	}
	// Staged: 1 ran the command.
	for choice, want := range map[string][]string{"1": {"1"}, "yes, run": {"1"}, "no": {"4"}} {
		if got := keysFor(t, p, choice); !slices.Equal(got, want) {
			t.Errorf("choose(%q) keys = %q, want %q", choice, got, want)
		}
	}
}

// A narrow pane wraps agy's option labels, and the command, flush to the left
// edge, and cuts the footer short.
func TestParsePromptAgyNarrow(t *testing.T) {
	mcp, ok := parsePrompt(screen(t, "agy-mcp-narrow.txt"))
	if !ok {
		t.Fatal("no MCP prompt found")
	}
	if !mcp.Numbered || len(mcp.Options) != 6 || !mcp.Options[0].Selected {
		t.Fatalf("options = %+v", mcp.Options)
	}
	if got := mcp.Options[1].Label; got != "Yes, and always allow tool 'examples/inspect- widget-ids' in this conversation" {
		t.Errorf("wrapped option 2 = %q", got)
	}
	if got := mcp.Options[3].Label; got != "No, deny tool call" {
		t.Errorf("option 4 = %q", got)
	}
	if got := mcp.Summary(); got != "MCP: examples/inspect-widget-ids" {
		t.Errorf("summary = %q", got)
	}
	if got := keysFor(t, mcp, "4"); !slices.Equal(got, []string{"4"}) {
		t.Errorf("keys = %q", got)
	}

	cmd, ok := parsePrompt(screen(t, "agy-command-narrow.txt"))
	if !ok {
		t.Fatal("no command prompt found")
	}
	want := []string{"Yes, run command", "Yes, and always allow in this conversation for commands that start with 'mkdir'", "Yes, and always allow for commands that start with 'mkdir' (Persist to settings.json)", "No, cancel"}
	if !cmd.Numbered || !slices.Equal(labels(cmd), want) || !cmd.Options[0].Selected {
		t.Fatalf("options = %q", labels(cmd))
	}
	if want := []string{"Command", "Requesting permission for:", "mkdir -p out3/some/deeper/directory/path &&", "touch", "out3/some/deeper/directory/path/hello-world.tx", "t", "Run this command?"}; !slices.Equal(cmd.Lines, want) {
		t.Errorf("lines = %q", cmd.Lines)
	}
	if got := cmd.Summary(); got != "Command: mkdir -p out3/some/deeper/directory/path &&" {
		t.Errorf("summary = %q", got)
	}

	// Flush continuation lines are agy's alone: under another agent's footer
	// they end the menu, so it is not read.
	escaped := strings.Replace(screen(t, "agy-mcp-narrow.txt"), "↑/↓ Navigate · tab Amend", "Esc to cancel", 1)
	if p, ok := parsePrompt(escaped); ok {
		t.Errorf("flush wraps under an esc footer parsed as %+v", p)
	}
}

func TestPromptHashAgy(t *testing.T) {
	raw := screen(t, "agy-mcp-6.txt")
	a, _ := parsePrompt(raw)
	if again, _ := parsePrompt(raw); again.Hash != a.Hash {
		t.Fatalf("hash %s then %s for the same screen", a.Hash, again.Hash)
	}
	// The cursor moves, the footer changes and the conversation above the
	// title scrolls while the same prompt shows.
	moved := strings.Replace(raw, "> 1. Yes", "  1. Yes", 1)
	moved = strings.Replace(moved, "  2. Yes, and", "> 2. Yes, and", 1)
	moved = strings.Replace(moved, "↑/↓ Navigate · tab Amend", "↑/↓ Navigate · tab Am", 1)
	moved = strings.Replace(moved, "> Try the same call once more", "> Try that call again", 1)
	b, ok := parsePrompt(moved)
	if !ok || b.Hash != a.Hash || !b.Options[1].Selected || b.Options[0].Selected {
		t.Errorf("hash %s vs %s (ok %v), options %+v", a.Hash, b.Hash, ok, b.Options)
	}
	other, _ := parsePrompt(strings.ReplaceAll(raw, "examples/inspect-widget-ids", "examples/remove-widget-ids"))
	if other.Hash == a.Hash {
		t.Error("a different tool hashed the same")
	}
	retitled, _ := parsePrompt(strings.Replace(raw, "\nMCP\n─", "\nCommand\n─", 1))
	if retitled.Hash == a.Hash || retitled.Lines[0] != "Command" {
		t.Errorf("a different title hashed the same: %q", retitled.Lines)
	}
	cmd, _ := parsePrompt(screen(t, "agy-command-4.txt"))
	cut, _ := parsePrompt(strings.Replace(screen(t, "agy-command-4.txt"), "ctrl+g edit/expand command", "ctrl+g edit/expand comm", 1))
	if cmd.Hash != cut.Hash {
		t.Errorf("a cut footer changed the hash: %s vs %s", cmd.Hash, cut.Hash)
	}
}

func TestParsePromptAgyNone(t *testing.T) {
	for _, name := range []string{"agy-idle.txt", "agy-working.txt"} {
		if p, ok := parsePrompt(screen(t, name)); ok {
			t.Errorf("%s parsed as %+v", name, p)
		}
	}
	for name, s := range map[string]string{
		// A numbered list in the conversation, no option under the cursor.
		"list": "● Here is the plan:\n  1. Read the code\n  2. Fix it\n\n  ↑/↓ Navigate · tab Amend\n",
		// The footer right under a rule: no options.
		"rule": "MCP\n" + strings.Repeat("─", 40) + "\n\n  ↑/↓ Navigate · tab Amend\n",
		// Two options under the cursor.
		"two cursors": "Allow calling this tool?\n> 1. Yes\n> 2. No\n\n  ↑/↓ Navigate · tab Amend\n",
		// One option.
		"one option": "Allow calling this tool?\n> 1. Yes\n\n  ↑/↓ Navigate · tab Amend\n",
		// The words mid-line, not agy's footer.
		"mid-line": "Allow calling this tool?\n> 1. Yes\n  2. No\n\nPress ↑/↓ Navigate to move\n",
	} {
		if p, ok := parsePrompt(s); ok {
			t.Errorf("%s parsed as %+v", name, p)
		}
	}
}

// muse-bash-2.txt is a herdr visible read of a staged muse worker at an
// approval prompt (escalated bash, 39-column pane, so the title and the
// second option are cut at the pane edge and the command wraps).
func TestParsePromptMuseBash(t *testing.T) {
	p, ok := parsePrompt(screen(t, "muse-bash-2.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	if !p.Numbered || len(p.Options) != 2 || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if want := []string{"Yes, proceed (y)", "No, and tell Muse Code what to do"}; !slices.Equal(labels(p), want) {
		t.Errorf("options = %q", labels(p))
	}
	if len(p.Lines) == 0 || !strings.HasPrefix(p.Lines[0], "Would you like to run the following") {
		t.Errorf("lines = %q", p.Lines)
	}
	if !slices.Contains(p.Lines, "$ mkdir -p out2 && touch") || !slices.Contains(p.Lines, "out2/hello.txt") {
		t.Errorf("command missing from %q", p.Lines)
	}
	for _, l := range p.Lines {
		if strings.Contains(l, "Calling tools") || strings.Contains(l, "last event") || strings.Contains(l, "approval defaults") {
			t.Errorf("screen furniture in lines: %q", l)
		}
	}
	if p.Countdown != "" || len(p.Hash) != 8 {
		t.Errorf("countdown %q hash %q", p.Countdown, p.Hash)
	}
}

func TestParsePromptMuseBashWide(t *testing.T) {
	p, ok := parsePrompt(screen(t, "muse-bash-wide.txt"))
	if !ok {
		t.Fatal("no prompt found")
	}
	want := []string{"Yes, proceed (y)", "No, and tell Muse Code what to do differently (esc)"}
	if !p.Numbered || !slices.Equal(labels(p), want) || !p.Options[0].Selected {
		t.Fatalf("options = %+v", p.Options)
	}
	if want := []string{"Would you like to run the following command?", "$ mkdir -p out2 && touch out2/world.txt"}; !slices.Equal(p.Lines, want) {
		t.Errorf("lines = %q", p.Lines)
	}
	// Digit keys answer a muse prompt (staged: 2 denied, 1 approved and ran).
	for choice, want := range map[string][]string{"1": {"1"}, "no": {"2"}, "yes": {"1"}} {
		o, err := p.choose(choice)
		if err != nil {
			t.Errorf("choose(%q): %v", choice, err)
			continue
		}
		if got := p.keys(o); !slices.Equal(got, want) {
			t.Errorf("choose(%q) keys = %q, want %q", choice, got, want)
		}
	}
}

func TestPromptHashIgnoresMuseSpinnerAndCursor(t *testing.T) {
	raw := screen(t, "muse-bash-2.txt")
	// The spinner's elapsed time and the "last event" line above the box
	// change on every read, and the cursor moves, without the prompt
	// changing.
	moved := strings.Replace(raw, "⟩ 1. Yes", "  1. Yes", 1)
	moved = strings.Replace(moved, "  2. No", "⟩ 2. No", 1)
	moved = strings.ReplaceAll(moved, "3m 26s", "9m 59s")
	moved = strings.ReplaceAll(moved, "3m 11s", "9m 44s")
	a, okA := parsePrompt(raw)
	b, okB := parsePrompt(moved)
	if !okA || !okB {
		t.Fatalf("parsed %v / %v", okA, okB)
	}
	if a.Hash != b.Hash || !b.Options[1].Selected {
		t.Errorf("hash %s vs %s, selected %+v", a.Hash, b.Hash, b.Options)
	}
	other, _ := parsePrompt(strings.Replace(raw, "touch\n    out2/hello.txt", "touch\n    out2/other.txt", 1))
	if other.Hash == a.Hash {
		t.Error("a different command hashed the same")
	}
}

func TestParsePromptNone(t *testing.T) {
	if p, ok := parsePrompt(screen(t, "claude-idle.txt")); ok {
		t.Errorf("idle screen parsed as %+v", p)
	}
	if p, ok := parsePrompt(screen(t, "muse-idle.txt")); ok {
		t.Errorf("muse idle screen parsed as %+v", p)
	}
	working := "● Here is the plan:\n  1. Read the code\n  2. Fix it\n\n────────────────────────────────\n❯ \n────────────────────────────────\n  ⏸ manual mode on · esc to interrupt · ← for agents\n"
	if p, ok := parsePrompt(working); ok {
		t.Errorf("working screen parsed as %+v", p)
	}
	if _, ok := parsePrompt(""); ok {
		t.Error("empty screen parsed as a prompt")
	}
}

func TestPromptHashIgnoresCursorAndFooter(t *testing.T) {
	screen := screen(t, "claude-bash-4.txt")
	moved := strings.Replace(strings.Replace(screen, " ❯ 1. Yes", "   1. Yes", 1), "   2. Yes, and", " ❯ 2. Yes, and", 1)
	moved = strings.Replace(moved, "Esc to cancel · Tab to amend", "Esc to cancel", 1)
	a, _ := parsePrompt(screen)
	b, ok := parsePrompt(moved)
	if !ok || a.Hash != b.Hash || !b.Options[1].Selected {
		t.Errorf("hash %s vs %s (ok %v)", a.Hash, b.Hash, ok)
	}
	other, _ := parsePrompt(strings.Replace(screen, "\n mkdir -p out2", "\n rm -rf out2", 1))
	if other.Hash == a.Hash {
		t.Error("a different command hashed the same")
	}
}

func TestChoose(t *testing.T) {
	p, _ := parsePrompt(screen(t, "claude-bash-4.txt"))
	for choice, want := range map[string]int{"1": 1, "4": 4, "no": 4, "No": 4, "yes": 1, "yes, and switch": 3} {
		o, err := p.choose(choice)
		if err != nil || o.Number != want {
			t.Errorf("choose(%q) = %d, %v; want %d", choice, o.Number, err, want)
		}
	}
	for _, bad := range []string{"0", "5", "yes,", "maybe"} {
		if _, err := p.choose(bad); err == nil {
			t.Errorf("choose(%q) succeeded", bad)
		}
	}
	o, _ := p.choose("4")
	if got := p.keys(o); !slices.Equal(got, []string{"4"}) {
		t.Errorf("keys = %q", got)
	}
}

// fakePane is a worker's screen: keys replace it with what follows them.
type fakePane struct {
	screens []string
	sent    [][]string
	notes   []string
	level   int
}

func (f *fakePane) env() promptEnv {
	return promptEnv{
		show: func(id string) (Bead, error) { return Bead{ID: id, Status: StatusInProgress}, nil },
		agent: func(host, name string) (*Agent, error) {
			return &Agent{Name: name, Status: "blocked", PaneID: "w1:p1"}, nil
		},
		read: func(host, pane string) (string, error) { return f.screens[0], nil },
		keys: func(host, pane string, keys ...string) error {
			f.sent = append(f.sent, keys)
			if len(f.screens) > 1 {
				f.screens = f.screens[1:]
			}
			return nil
		},
		note:  func(id, text string) error { f.notes = append(f.notes, text); return nil },
		sleep: func(time.Duration) {},
		level: func(string) (int, string) { return f.level, "" },
	}
}

func TestAnswerPrompt(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	msg, err := answerPrompt(f.env(), "backend-ab12", "1", p.Hash, "TJ", -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"1"}) {
		t.Errorf("sent %q", f.sent)
	}
	if !strings.Contains(msg, "1 Yes") {
		t.Errorf("msg = %q", msg)
	}
	want := "PROMPT ANSWERED: 1 Yes to Bash command: Create out2 directory and touch hello.txt [" + p.Hash + "] by TJ"
	if !slices.Equal(f.notes, []string{want}) {
		t.Errorf("notes = %q", f.notes)
	}
}

func TestAnswerPromptMuse(t *testing.T) {
	bash := screen(t, "muse-bash-wide.txt")
	p, ok := parsePrompt(bash)
	if !ok {
		t.Fatal("no prompt found")
	}
	f := &fakePane{screens: []string{bash, screen(t, "muse-idle.txt")}}
	msg, err := answerPrompt(f.env(), "backend-ab12", "1", p.Hash, "TJ", -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"1"}) {
		t.Errorf("sent %q", f.sent)
	}
	if !strings.Contains(msg, "1 Yes, proceed (y)") {
		t.Errorf("msg = %q", msg)
	}
	if len(f.notes) != 1 || !strings.HasPrefix(f.notes[0], "PROMPT ANSWERED: 1 Yes, proceed (y) to ") || !strings.Contains(f.notes[0], "["+p.Hash+"] by TJ") {
		t.Errorf("notes = %q", f.notes)
	}
	// The usual refusal: a hash read from an earlier (different) prompt.
	stale := &fakePane{screens: []string{screen(t, "muse-bash-2.txt")}}
	if _, err := answerPrompt(stale.env(), "backend-ab12", "1", p.Hash, "TJ", -1); err == nil || !strings.Contains(err.Error(), "the prompt changed") {
		t.Fatalf("stale hash: err = %v", err)
	}
	if len(stale.sent) != 0 || len(stale.notes) != 0 {
		t.Errorf("stale hash sent %q, noted %q", stale.sent, stale.notes)
	}
}

func TestAnswerPromptAgy(t *testing.T) {
	mcp := screen(t, "agy-mcp-6.txt")
	p, ok := parsePrompt(mcp)
	if !ok {
		t.Fatal("no prompt found")
	}
	f := &fakePane{screens: []string{mcp, screen(t, "agy-idle.txt")}}
	msg, err := answerPrompt(f.env(), "backend-ab12", "4", p.Hash, "TJ", -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"4"}) {
		t.Errorf("sent %q", f.sent)
	}
	if !strings.Contains(msg, "4 No, deny tool call to MCP: examples/inspect-widget-ids") {
		t.Errorf("msg = %q", msg)
	}
	want := "PROMPT ANSWERED: 4 No, deny tool call to MCP: examples/inspect-widget-ids [" + p.Hash + "] by TJ"
	if !slices.Equal(f.notes, []string{want}) {
		t.Errorf("notes = %q", f.notes)
	}
	// The coordinator allows once within the level, never always.
	for _, c := range []struct {
		choice string
		ok     bool
	}{{"1", true}, {"2", false}, {"3", false}, {"5", false}} {
		f := &fakePane{screens: []string{mcp, screen(t, "agy-working.txt")}, level: 7}
		_, err := answerPrompt(f.env(), "backend-ab12", c.choice, p.Hash, "coordinator", 2)
		if c.ok != (err == nil) || c.ok != (len(f.sent) == 1) {
			t.Errorf("coordinator answering %s: err = %v, sent %q", c.choice, err, f.sent)
		}
	}
}

func TestAnswerPromptRefusesChangedPrompt(t *testing.T) {
	bash, _ := parsePrompt(screen(t, "claude-bash-4.txt"))
	f := &fakePane{screens: []string{screen(t, "claude-write-3.txt")}}
	_, err := answerPrompt(f.env(), "backend-ab12", "1", bash.Hash, "coordinator", 9)
	if err == nil || !strings.Contains(err.Error(), "the prompt changed") {
		t.Fatalf("err = %v", err)
	}
	if len(f.sent) != 0 || len(f.notes) != 0 {
		t.Errorf("sent %q, noted %q", f.sent, f.notes)
	}
}

func TestAnswerPromptGone(t *testing.T) {
	f := &fakePane{screens: []string{screen(t, "claude-idle.txt")}}
	_, err := answerPrompt(f.env(), "backend-ab12", "1", "abcd1234", "coordinator", 9)
	if !errors.Is(err, errNoPrompt) || len(f.sent) != 0 {
		t.Fatalf("err = %v, sent %q", err, f.sent)
	}
	if _, err := answerPrompt(f.env(), "backend-ab12", "1", "", "coordinator", 9); err == nil || !strings.Contains(err.Error(), "--expect") {
		t.Errorf("no --expect: err = %v", err)
	}
}

func TestAnswerPromptStillShowing(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash}, level: 9}
	_, err := answerPrompt(f.env(), "backend-ab12", "no", p.Hash, "coordinator", 9)
	if err == nil || !strings.Contains(err.Error(), "still showing") {
		t.Fatalf("err = %v", err)
	}
	if len(f.notes) != 0 {
		t.Errorf("noted an unconfirmed answer: %q", f.notes)
	}
}

func TestShowPrompt(t *testing.T) {
	f := &fakePane{screens: []string{screen(t, "claude-write-3.txt")}}
	out, err := showPrompt(f.env(), "backend-ab12")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := parsePrompt(f.screens[0])
	for _, want := range []string{"[" + p.Hash + "]", "Create file\nnotes2.md\n", "❯ 1. Yes\n", "  3. No\n", "quartermaster answer backend-ab12 <choice> --expect " + p.Hash} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestBlockedPromptReachesInboxOncePerPrompt(t *testing.T) {
	bash, _ := parsePrompt(screen(t, "claude-autodeny.txt"))
	th := thread(bead(StatusInProgress), agent("blocked", 2), nil)
	th.Prompt = &bash
	prev := Snapshot{Group: GroupWorking, AgentStatus: "working"}
	o := transition(th, prev, false, t0)
	if len(o.Events) != 1 || !o.Notify {
		t.Fatalf("events = %+v", o.Events)
	}
	want := "backend-ab12 is at an approval prompt [" + bash.Hash + "]: Bash command: Create out2 directory and touch hello.txt (1 Yes · 2 Yes, and don't ask again for mkdir -p out2 and… · 3 Yes, and switch to auto mode · auto mode handles… · 4 No, auto-denies in 1:42); answer with `quartermaster answer backend-ab12 <choice> --expect " + bash.Hash + "`"
	if o.Events[0].Summary != want {
		t.Errorf("summary =\n%s\nwant\n%s", o.Events[0].Summary, want)
	}
	prev = snapshot(th, prev, t0)
	if o := transition(th, prev, false, t0.Add(time.Minute)); len(o.Events) != 0 {
		t.Errorf("same prompt announced again: %+v", o.Events)
	}
	write, _ := parsePrompt(screen(t, "claude-write-3.txt"))
	th.Prompt = &write
	if o := transition(th, prev, false, t0.Add(2*time.Minute)); len(o.Events) != 1 || !strings.Contains(o.Events[0].Summary, "["+write.Hash+"]: Create file: notes2.md") {
		t.Errorf("the next prompt: %+v", o.Events)
	}
	// Unreadable, the prompt is still announced as before.
	th.Prompt = nil
	if o := transition(th, Snapshot{Group: GroupWorking}, false, t0); len(o.Events) != 1 || !strings.Contains(o.Events[0].Summary, "waiting at an approval or question prompt") {
		t.Errorf("no prompt read: %+v", o.Events)
	}
}

// The coordinator answers only within the bead's level, by the class of what
// the answer releases; classifier denials, standing options and answers it
// didn't classify are 9.
func TestAnswerPromptEnforcesLevel(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	deny := screen(t, "claude-autodeny.txt")
	idle := screen(t, "claude-idle.txt")
	for _, c := range []struct {
		name, screen, choice, by string
		class, level             int
		want                     string // note prefix; "" = refused
	}{
		{"within level", bash, "1", "coordinator", 2, 4, "AUTO: [coordinator L4 C2] PROMPT ANSWERED: 1 Yes"},
		{"above level", bash, "1", "coordinator", 5, 4, ""},
		{"unclassified", bash, "1", "coordinator", -1, 7, ""},
		{"don't ask again", bash, "2", "coordinator", 2, 7, ""},
		{"mode switch", bash, "3", "coordinator", 2, 7, ""},
		{"classifier denial", deny, "1", "coordinator", 1, 7, ""},
		{"classifier denial at 9", deny, "1", "coordinator", 1, 9, "AUTO: [coordinator L9 C9]"},
		{"TJ", deny, "2", "TJ", -1, 0, "PROMPT ANSWERED: 2 Yes, and don't ask"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, _ := parsePrompt(c.screen)
			f := &fakePane{screens: []string{c.screen, idle}, level: c.level}
			_, err := answerPrompt(f.env(), "backend-ab12", c.choice, p.Hash, c.by, c.class)
			if c.want == "" {
				if !errors.Is(err, errNotAutonomous) || len(f.sent) != 0 || len(f.notes) != 0 {
					t.Fatalf("err = %v, sent %q, notes %q; want a refusal", err, f.sent, f.notes)
				}
				return
			}
			if err != nil || len(f.notes) != 1 || !strings.HasPrefix(f.notes[0], c.want) {
				t.Fatalf("err = %v, notes %q; want %q...", err, f.notes, c.want)
			}
		})
	}
}
