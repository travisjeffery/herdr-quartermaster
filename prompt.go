package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ApprovalPrompt is a selection prompt an agent's pane is showing: a tool
// approval, a folder-trust question. It is parsed from the screen text, which
// the agent controls, so it describes what is shown, never what is safe.
type ApprovalPrompt struct {
	// Lines are the prompt above its options: its title ("Bash command"), the
	// command or file it is about, and its question. Separators are dropped.
	Lines   []string
	Options []PromptOption
	// Numbered menus answer with the option's digit; the others by moving the
	// cursor and pressing enter.
	Numbered bool
	// Countdown is how long until the agent denies the request on its own
	// (Claude Code's auto-deny), "" when it shows none.
	Countdown string
	// Hash identifies the prompt across reads: the cursor, the footer and the
	// countdown, which change while the same prompt shows, are left out.
	Hash string
	// askID is set for a pi worker's ask, read from its control socket
	// rather than its screen, and answered there (picontrol.go).
	askID string
}

type PromptOption struct {
	Number   int // 1-based position
	Label    string
	Selected bool
}

var (
	optionRe    = regexp.MustCompile(`^(\s*)([❯›>⟩]\s*)?(\d+)\.\s+(.*)$`)
	cursorRe    = regexp.MustCompile(`^(\s*)[❯›>⟩]\s+(.*)$`)
	footerRe    = regexp.MustCompile(`(?i)\b(esc|enter) to\b|press enter|\benter (?:to )?confirm\b`)
	countdownRe = regexp.MustCompile(`will automatically deny this request in (.+?), to avoid`)
	// navFooterRe is agy's key hint under a selection menu: "↑/↓ Navigate ·
	// tab Amend" under a tool approval, "↑/↓ Navigate · enter Confirm" under
	// its trust prompt. A narrow pane cuts it short rather than wrapping it.
	navFooterRe = regexp.MustCompile(`^\s*↑/↓ Navigate\b`)
)

// navTitleMax bounds the title agy draws on the line above its prompt's
// rule ("MCP", "Command").
const navTitleMax = 40

// promptHeaderMax bounds how far above its options a prompt's text is looked
// for when no rule line marks its top.
const promptHeaderMax = 20

// parsePrompt finds the selection prompt at the bottom of a pane's text. A
// prompt ends in a footer naming esc or enter ("Esc to cancel"), or agy's
// "↑/↓ Navigate" key hint, right below its options, with one of them under
// the cursor; anything else on screen, a numbered list in the conversation
// included, is not a prompt. A screen with no such footer can still hold a
// boxed prompt (parseBoxedPrompt).
//
// agy draws its approval's title ("MCP", "Command") on the line above the
// rule that tops the prompt, and a narrow pane wraps its option labels flush
// to the left edge rather than under the label (numberedMenu's flush).
func parsePrompt(screen string) (ApprovalPrompt, bool) {
	lines := strings.Split(strings.ReplaceAll(screen, "\r", ""), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	end := len(lines) - 1
	for end >= 0 && lines[end] == "" {
		end--
	}
	if end < 0 {
		return ApprovalPrompt{}, false
	}
	nav := navFooterRe.MatchString(lines[end])
	if !nav && !footerRe.MatchString(lines[end]) {
		return parseBoxedPrompt(lines, end)
	}
	// The option block: the non-blank lines right above the footer.
	last := end - 1
	for last >= 0 && lines[last] == "" {
		last--
	}
	if last < 0 || isRule(lines[last]) {
		return ApprovalPrompt{}, false
	}
	first := last
	for first > 0 && lines[first-1] != "" && !isRule(lines[first-1]) {
		first--
	}
	opts, numbered, skip, ok := parseOptions(lines[first:last+1], nav)
	if !ok {
		return ApprovalPrompt{}, false
	}
	// The question can sit right above the options with no blank line between.
	first += skip
	var p ApprovalPrompt
	p.Options, p.Numbered = opts, numbered
	p.Lines, p.Countdown = promptText(lines, first, nav)
	p.Hash = promptHash(p)
	return p, true
}

// promptText is the prompt's text above its options at lines[first]: up to
// the rule line above it, or a bounded look-up, and for agy (nav) the title
// above that rule.
func promptText(lines []string, first int, nav bool) (text []string, countdown string) {
	top, title := first-promptHeaderMax, ""
	for i := first - 1; i >= 0 && i >= first-promptHeaderMax; i-- {
		if isRule(lines[i]) {
			top = i + 1
			if nav {
				title = navTitle(lines, i)
			}
			break
		}
	}
	text, countdown = headerLines(lines[max(top, 0):first])
	if title != "" {
		text = append([]string{title}, text...)
	}
	return text, countdown
}

// navTitle is the title agy draws right above the rule at lines[rule]: a
// short line at the left edge with a blank line (or the screen's top) above
// it. The conversation above, its turns indented or marked, is not one.
func navTitle(lines []string, rule int) string {
	if rule < 1 {
		return ""
	}
	t := lines[rule-1]
	if t == "" || indent(t) > 0 || isRule(t) || len([]rune(t)) > navTitleMax || cursorRe.MatchString(t) {
		return ""
	}
	if rule >= 2 && lines[rule-2] != "" {
		return ""
	}
	return t
}

// headerLines is a prompt's text above its options: blank and separator
// lines dropped, an auto-deny countdown read out of its line.
func headerLines(raw []string) (lines []string, countdown string) {
	for _, l := range raw {
		l = strings.TrimSpace(l)
		if l == "" || isSeparator(l) {
			continue
		}
		if m := countdownRe.FindStringSubmatch(l); m != nil {
			countdown = m[1]
			continue
		}
		lines = append(lines, l)
	}
	return lines, countdown
}

// boxedHeaderMax bounds how far above its options a boxed prompt's top rule
// is looked for: its title plus a command wrapped by a narrow pane.
const boxedHeaderMax = 120

// parseBoxedPrompt reads a prompt drawn between two rules at the bottom of
// the screen, with the agent's status line below the lower rule and no
// esc/enter footer (muse's approval box): a title ("Would you like to run
// the following command?"), the command or action it is about, its options
// under a ⟩ cursor, and a hint line ("Change approval defaults in
// /permissions"). The spinner lines above the top rule, whose elapsed time
// ticks while the prompt shows, stay out of the prompt and its hash.
func parseBoxedPrompt(lines []string, end int) (ApprovalPrompt, bool) {
	// The lower rule: within a few lines of the bottom, the status line
	// (which a narrow pane may wrap) below it.
	low := -1
	for i := end; i >= 0 && i >= end-3; i-- {
		if isRule(lines[i]) {
			low = i
			break
		}
	}
	if low < 0 || low == end {
		return ApprovalPrompt{}, false
	}
	last := low - 1
	for last >= 0 && lines[last] == "" {
		last--
	}
	if last < 0 {
		return ApprovalPrompt{}, false
	}
	// The top rule above the options and the text they are about.
	top := -1
	for i := last - 1; i >= 0 && i >= last-boxedHeaderMax; i-- {
		if isRule(lines[i]) {
			top = i + 1
			break
		}
	}
	if top < 0 {
		return ApprovalPrompt{}, false
	}
	// The box ends in its options, or in a hint line below them.
	for _, optEnd := range []int{last, last - 1} {
		for optEnd >= top && lines[optEnd] == "" {
			optEnd--
		}
		if optEnd < top {
			break
		}
		opts, numbered, skip, ok := parseOptions(lines[top:optEnd+1], false)
		if !ok {
			continue
		}
		var p ApprovalPrompt
		p.Options, p.Numbered = opts, numbered
		p.Lines, p.Countdown = headerLines(lines[top : top+skip])
		p.Hash = promptHash(p)
		return p, true
	}
	return ApprovalPrompt{}, false
}

// parseOptions reads an option block: a numbered menu (1. Yes, 2. No, with
// wrapped labels continuing on indented lines, or at any indent when flush)
// or a plain one, each option on its own line, one of them under the cursor.
// Lines before the first option are the question; skip is how many there are.
func parseOptions(block []string, flush bool) (opts []PromptOption, numbered bool, skip int, ok bool) {
	// The menu is the last "1." that starts one: a file or command shown above
	// it can hold numbered lines of its own.
	for start := len(block) - 1; start >= 0; start-- {
		if m := optionRe.FindStringSubmatch(block[start]); m != nil && m[3] == "1" {
			if opts, ok := numberedMenu(block[start:], flush); ok {
				return opts, true, start, true
			}
		}
	}
	// A plain menu: the cursor line and the lines at its label's column, at the
	// end of the block.
	col := -1
	for _, l := range block {
		if m := cursorRe.FindStringSubmatch(l); m != nil {
			col = len([]rune(l)) - len([]rune(m[2]))
			break
		}
	}
	if col < 0 {
		return nil, false, 0, false
	}
	for i, l := range block {
		if m := cursorRe.FindStringSubmatch(l); m != nil && len([]rune(l))-len([]rune(m[2])) == col {
			opts = append(opts, PromptOption{Number: len(opts) + 1, Label: strings.TrimSpace(m[2]), Selected: true})
		} else if indent(l) == col {
			opts = append(opts, PromptOption{Number: len(opts) + 1, Label: strings.TrimSpace(l)})
		} else {
			// The question above the options, at another indent.
			opts, skip = nil, i+1
		}
	}
	return opts, false, skip, validMenu(opts)
}

// numberedMenu reads lines from option 1 on: each option numbered in turn, a
// wrapped label continuing on lines indented at least to its own column, or,
// when flush (agy in a narrow pane), on any non-blank line.
func numberedMenu(lines []string, flush bool) ([]PromptOption, bool) {
	var opts []PromptOption
	textCol := 0
	for _, l := range lines {
		if m := optionRe.FindStringSubmatch(l); m != nil {
			n, _ := strconv.Atoi(m[3])
			if n != len(opts)+1 {
				return nil, false
			}
			opts = append(opts, PromptOption{Number: n, Label: strings.TrimSpace(m[4]), Selected: m[2] != ""})
			textCol = len([]rune(l)) - len([]rune(m[4]))
			continue
		}
		if strings.TrimSpace(l) == "" || (!flush && indent(l) < textCol) {
			return nil, false
		}
		opts[len(opts)-1].Label += " " + strings.TrimSpace(l)
	}
	return opts, validMenu(opts)
}

// validMenu is at least two options with exactly one under the cursor.
func validMenu(opts []PromptOption) bool {
	sel := 0
	for _, o := range opts {
		if o.Selected {
			sel++
		}
	}
	return len(opts) >= 2 && sel == 1
}

func indent(l string) int { return len([]rune(l)) - len([]rune(strings.TrimLeft(l, " "))) }

// isRule is a box-drawing line that marks the top of a prompt.
func isRule(l string) bool {
	l = strings.TrimSpace(l)
	return len([]rune(l)) >= 20 && strings.Trim(l, "─━") == ""
}

// isSeparator is a dashed line inside a prompt, around the command it shows.
func isSeparator(l string) bool {
	return strings.Trim(l, "─━╌┄┈-") == ""
}

// promptHash is a short digest of the prompt's text and options, whitespace
// collapsed, so the same prompt hashes the same on every read.
func promptHash(p ApprovalPrompt) string {
	var b strings.Builder
	for _, l := range p.Lines {
		b.WriteString(strings.Join(strings.Fields(l), " "))
		b.WriteByte('\n')
	}
	for _, o := range p.Options {
		fmt.Fprintf(&b, "%d. %s\n", o.Number, strings.Join(strings.Fields(o.Label), " "))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:8]
}

// Summary is the prompt in one line: its title and what it is about.
func (p ApprovalPrompt) Summary() string {
	switch len(p.Lines) {
	case 0:
		return "a prompt"
	case 1:
		return shortTitle(p.Lines[0], 100)
	}
	// The second line is the command or file, unless it is a tip or a
	// lead-in to it (agy's "Requesting permission for:").
	detail := p.Lines[1]
	for _, l := range p.Lines[1:] {
		if !strings.HasPrefix(l, "Tip:") && !strings.HasSuffix(l, ":") {
			detail = l
			break
		}
	}
	return shortTitle(p.Lines[0]+": "+detail, 100)
}

// Choices lists the options in one line: 1 Yes · 2 No.
func (p ApprovalPrompt) Choices() string {
	var parts []string
	for _, o := range p.Options {
		parts = append(parts, fmt.Sprintf("%d %s", o.Number, shortTitle(o.Label, 50)))
	}
	return strings.Join(parts, " · ")
}

// String is the prompt as the prompt command prints it.
func (p ApprovalPrompt) String() string {
	var s strings.Builder
	for _, l := range p.Lines {
		s.WriteString(l + "\n")
	}
	for _, o := range p.Options {
		cur := "  "
		if o.Selected {
			cur = "❯ "
		}
		fmt.Fprintf(&s, "%s%d. %s\n", cur, o.Number, o.Label)
	}
	if p.Countdown != "" {
		fmt.Fprintf(&s, "auto-deny in %s\n", p.Countdown)
	}
	return s.String()
}

// choose resolves an answer to an option: its number, its label, or a prefix
// of exactly one label, ignoring case.
func (p ApprovalPrompt) choose(choice string) (PromptOption, error) {
	if n, err := strconv.Atoi(choice); err == nil {
		if n < 1 || n > len(p.Options) {
			return PromptOption{}, fmt.Errorf("no option %d; the prompt has %d", n, len(p.Options))
		}
		return p.Options[n-1], nil
	}
	c := strings.ToLower(strings.TrimSpace(choice))
	var prefixed []PromptOption
	for _, o := range p.Options {
		l := strings.ToLower(o.Label)
		if l == c {
			return o, nil
		}
		if c != "" && strings.HasPrefix(l, c) {
			prefixed = append(prefixed, o)
		}
	}
	if len(prefixed) == 1 {
		return prefixed[0], nil
	}
	return PromptOption{}, fmt.Errorf("%q matches %d options (%s); answer with its number", choice, len(prefixed), p.Choices())
}

// keys are the key presses that pick o: its digit in a numbered menu, else
// the cursor moved onto it and enter.
func (p ApprovalPrompt) keys(o PromptOption) []string {
	if p.Numbered {
		return []string{strconv.Itoa(o.Number)}
	}
	cur := 0
	for i, x := range p.Options {
		if x.Selected {
			cur = i
		}
	}
	var keys []string
	for i := cur; i < o.Number-1; i++ {
		keys = append(keys, "down")
	}
	for i := cur; i > o.Number-1; i-- {
		keys = append(keys, "up")
	}
	return append(keys, "enter")
}

// promptEnv is what the prompt and answer commands read and change.
type promptEnv struct {
	cfg   Config
	show  func(id string) (Task, error)
	agent func(host, name string) (*Agent, error)
	read  func(host, pane string) (string, error)
	keys  func(host, pane string, keys ...string) error
	note  func(id, text string) error
	// setStatus returns an answered needs_me task to in_progress (tapquestion.go).
	setStatus    func(id, status string) error
	commitAnswer func(expected Task, note string) error
	// runTasks reads revision-bearing snapshots and performs guarded Board writes.
	runTasks boardRunTasks
	// tell delivers text to a worker at rest, over its control socket when
	// it has one: how a tap answer reaches the worker it unblocks.
	tell  func(host string, a *Agent, text string) error
	sleep func(time.Duration)
	// piAsk reads the ask a pi worker is waiting on over its control socket:
	// ok false when it has no socket, so its screen is read instead.
	piAsk func(host string, a *Agent) (ask *piAsk, ok bool, err error)
	// piAnswer answers a pi worker's ask over its control socket.
	piAnswer func(a *Agent, id string, choice int, by string) error
}

func livePromptEnv(cfg Config, h Herdr) promptEnv {
	bd := Tasks{}
	return promptEnv{
		cfg:   cfg,
		show:  bd.Show,
		agent: agentOn(cfg, h),
		read: func(host, pane string) (string, error) {
			return cfg.herdrOn(h, host).Read(pane, promptReadLines, callTimeout)
		},
		keys: func(host, pane string, keys ...string) error {
			return cfg.herdrOn(h, host).SendKeys(pane, keys...)
		},
		note:         bd.Note,
		setStatus:    bd.SetStatus,
		commitAnswer: bd.commitNeedsMeAnswer,
		tell: func(host string, a *Agent, text string) error {
			_, err := promptPiAgent(cfg.herdrOn(h, host), *a, text)
			return err
		},
		sleep: time.Sleep,
		piAsk: piAskOf,
		piAnswer: func(a *Agent, id string, choice int, by string) error {
			c, ok := piControlFor(a.Name)
			if !ok {
				return fmt.Errorf("%s's control socket is gone", a.Name)
			}
			return c.Answer(id, choice, by)
		},
	}
}

// standingRe matches an option that changes future policy rather than
// answering this prompt: don't ask again, allow for the session, a mode
// switch.
var standingRe = regexp.MustCompile(`(?i)don'?t ask|do not ask|always|auto-accept|this session|\bmode\b|bypass`)

// refusingRe matches an option that declines the prompt. Declining once is not a
// grant, so anyone may choose it; a standing refusal still changes policy.
var refusingRe = regexp.MustCompile(`(?i)^\s*(no|deny|decline|reject|refuse|cancel|abort|stop)\b`)

// promptStopReason is why answering p with o stays with the operator: a
// classifier denial, which counts down; an option granting standing
// permission, which changes future policy rather than answering this
// prompt; or a prompt releasing a command that crosses a stop line, such as
// the infrastructure deletes a worker's guard asks about. "" is a routine
// prompt the coordinator may answer on the evidence.
func promptStopReason(p ApprovalPrompt, o PromptOption) string {
	if refusingRe.MatchString(o.Label) && !standingRe.MatchString(o.Label) {
		return ""
	}
	switch {
	case p.Countdown != "":
		return "a classifier denial"
	case standingRe.MatchString(o.Label):
		return "a standing-permission option"
	}
	return stopLineIn(strings.Join(p.Lines, "\n"))
}

// promptReadLines is how much of the screen is read: a prompt with a long
// command still fits.
const promptReadLines = 200

var errNoPrompt = errors.New("no prompt showing")

// readAgentPrompt reads the approval prompt a is showing: a pi worker's ask
// over its control socket when it has one, else the prompt parsed from its
// pane. Shared by workerPrompt and inbox --questions so both agree on what
// prompt is live and what --expect hash identifies it.
func readAgentPrompt(env promptEnv, host string, a *Agent) (ApprovalPrompt, error) {
	// A pi worker with a control socket asks there, not on screen.
	if env.piAsk != nil {
		ask, ok, err := env.piAsk(host, a)
		if ok {
			if err != nil {
				return ApprovalPrompt{}, fmt.Errorf("ask %s over its control socket: %w", a.Name, err)
			}
			if ask == nil {
				return ApprovalPrompt{}, fmt.Errorf("%s (%s): %w", a.Name, a.Status, errNoPrompt)
			}
			return ask.prompt(), nil
		}
	}
	if env.read == nil {
		return ApprovalPrompt{}, fmt.Errorf("%s (%s): %w", a.Name, a.Status, errNoPrompt)
	}
	screen, err := env.read(host, a.PaneID)
	if err != nil {
		return ApprovalPrompt{}, err
	}
	p, ok := parsePrompt(screen)
	if !ok {
		return ApprovalPrompt{}, fmt.Errorf("%s (%s): %w", a.Name, a.Status, errNoPrompt)
	}
	return p, nil
}

// workerPrompt reads the prompt a task's worker is showing. For Layer 2
// (layer2Target) it is the oldest question its own pi raised that still
// waits on the operator (layer2decisions.go).
func workerPrompt(env promptEnv, id string) (ApprovalPrompt, string, *Agent, error) {
	if id == layer2Target {
		p, a, err := layer2Prompt("")
		return p, localHost, a, err
	}
	b, err := env.show(id)
	if err != nil {
		return ApprovalPrompt{}, "", nil, err
	}
	host, name := taskHost(b), agentName(b.ID)
	if host == "" {
		host = localHost
	}
	a, err := env.agent(host, name)
	if err != nil {
		return ApprovalPrompt{}, host, nil, fmt.Errorf("find the worker%s: %w", onHost(host), err)
	}
	if a == nil {
		return ApprovalPrompt{}, host, nil, fmt.Errorf("%s has no worker running%s", id, onHost(host))
	}
	p, err := readAgentPrompt(env, host, a)
	if err != nil {
		return ApprovalPrompt{}, host, a, err
	}
	return p, host, a, nil
}

// promptFor is the prompt with hash a tap or answer means: the worker's one
// prompt, or for Layer 2 the question named by hash among those waiting.
func promptFor(env promptEnv, id, hash string) (ApprovalPrompt, string, *Agent, error) {
	if id == layer2Target {
		p, a, err := layer2Prompt(hash)
		return p, localHost, a, err
	}
	return workerPrompt(env, id)
}

// showPrompt is the prompt command: the worker's prompt, its hash, and how to
// answer it; for Layer 2, every question its pi raised that still waits.
func showPrompt(env promptEnv, id string) (string, error) {
	if id == layer2Target {
		return showLayer2Prompts(env.cfg)
	}
	p, _, a, err := workerPrompt(env, id)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s (%s) is at a prompt [%s]\n%s\nanswer: quartermaster answer %s <choice> --expect %s\n",
		a.Name, a.Status, p.Hash, p.String(), id, p.Hash), nil
}

// answerWait is how long answer waits for the prompt to clear.
const answerWait = 5 * time.Second

// answerPrompt is the answer command. It re-reads the worker's screen and
// presses the keys only if the prompt with hash expect is still the one
// showing, so an answer never lands on a prompt it wasn't meant for. It then
// waits for that prompt to go and notes the answer on the task.
//
// Anyone other than the operator answers a routine prompt only
// (promptStopReason), and the note starts AUTO:.
func answerPrompt(env promptEnv, id, choice, expect, by string) (string, error) {
	return answerPromptVia(env, id, choice, expect, by, "")
}

// answerPromptVia is answerPrompt with via naming how the operator's answer arrived
// (a phone tap, tap.go), appended to the PROMPT ANSWERED note so the audit
// trail carries the transport and its identity evidence. Every guard — the
// expected hash, the wait for the prompt to clear, the note, the journal —
// is this one path; a tap is only another way of reaching it.
func answerPromptVia(env promptEnv, id, choice, expect, by, via string) (string, error) {
	if expect == "" {
		return "", fmt.Errorf("--expect <hash> is required: read the prompt with `quartermaster prompt %s` first", id)
	}
	if id == layer2Target {
		// Layer 2's own question: answered by the operator alone, and kept
		// for its dialog's return rather than typed into a pane.
		return answerLayer2(env, choice, expect, by, via)
	}
	p, host, a, err := workerPrompt(env, id)
	if err != nil {
		return "", err
	}
	if p.Hash != expect {
		return "", fmt.Errorf("the prompt changed: %s now shows [%s] %s (%s), not [%s]; read it again with `quartermaster prompt %s`",
			a.Name, p.Hash, p.Summary(), p.Choices(), expect, id)
	}
	o, err := p.choose(choice)
	if err != nil {
		return "", err
	}
	auto := ""
	if !env.cfg.isOperator(by) {
		if stop := promptStopReason(p, o); stop != "" {
			return "", fmt.Errorf("refusing to answer %s for %s: %s stays with %s", id, by, stop, env.cfg.operatorName())
		}
		if br, tripped := breakerFor(id); tripped {
			return "", fmt.Errorf("%w: automated steps on %s are paused (%s)", errBreaker, id, br.Reason)
		}
		auto = autoPrefix(by)
	}
	if p.askID != "" {
		// The extension takes the answer at once, or refuses it.
		if err := env.piAnswer(a, p.askID, o.Number, by); err != nil {
			return "", fmt.Errorf("answer %s over its control socket: %w", a.Name, err)
		}
	} else {
		if err := env.keys(host, a.PaneID, p.keys(o)...); err != nil {
			return "", fmt.Errorf("send keys to %s: %w", a.Name, err)
		}
		cleared := false
		for waited := time.Duration(0); waited < answerWait; waited += 250 * time.Millisecond {
			env.sleep(250 * time.Millisecond)
			screen, err := env.read(host, a.PaneID)
			if err != nil {
				continue
			}
			if now, ok := parsePrompt(screen); !ok || now.Hash != expect {
				cleared = true
				break
			}
		}
		if !cleared {
			return "", fmt.Errorf("sent %q to %s but prompt [%s] is still showing", strings.Join(p.keys(o), " "), a.Name, expect)
		}
	}
	noteDecisionAnswered(decisionOutcome{Kind: decisionKindPrompt, Task: id, Subject: p.Hash, Question: p.Summary(), Answer: fmt.Sprintf("%d %s", o.Number, o.Label), By: by, Via: via})
	msg := fmt.Sprintf("answered %s: %d %s to %s", a.Name, o.Number, o.Label, p.Summary())
	note := fmt.Sprintf("PROMPT ANSWERED: %d %s to %s [%s] by %s", o.Number, shortTitle(o.Label, 60), p.Summary(), p.Hash, by)
	if via != "" {
		note += " via " + via
	}
	if auto != "" {
		note = auto + " " + note
	}
	if err := env.note(id, note); err != nil {
		return msg, fmt.Errorf("answered, but noting it on %s failed: %w", id, err)
	}
	if err := appendJournal(journalRecord{At: time.Now(), Kind: journalPrompt, Task: id, Class: -1, Text: note}); err != nil {
		return msg, fmt.Errorf("answered, but journaling it failed: %w", err)
	}
	return msg, nil
}

// `quartermaster prompt`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "prompt", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		_, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster prompt <task>")
		}
		out, err := showPrompt(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0])
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	}})
}

// `quartermaster answer`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "answer", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, perr := parseGenericFlags(env.Name, args)
		if perr != nil {
			return perr
		}
		if len(pos) != 2 {
			return fmt.Errorf("usage: quartermaster answer <task> <choice> --expect <hash> [--question] [--by coordinator|%s] [--reason R]", cfg.operatorName())
		}
		var (
			msg string
			err error
		)
		if *g.questionFlag && pos[0] != layer2Target {
			msg, err = answerNeedsMeBy(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0], pos[1], "", *g.expect, *g.by, "cli", *g.reasonFlag)
		} else {
			msg, err = answerPrompt(livePromptEnv(cfg, h.on(cfg.coordSocket())), pos[0], pos[1], *g.expect, *g.by)
		}
		if msg != "" {
			fmt.Println(msg)
		}
		return err
	}})
}
