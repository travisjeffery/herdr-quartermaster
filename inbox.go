package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// InboxCondition identifies the observation that keeps an item actionable.
// An empty key on an older event means its resource identity is unknown, not
// that an arbitrary current prompt/head is the same one. Archives keep the
// original bytes and filenames: coordinator acknowledgements rely on them.
type InboxCondition struct {
	Kind string `json:"kind"`
	Task string `json:"bead,omitempty"` // compat: phase B (#434)
	Key  string `json:"key,omitempty"`
}

func defaultInboxCondition(e Event) *InboxCondition {
	kind := "active"
	switch e.Kind {
	case "closed", EventAutoClosed:
		kind = "manual"
	case EventLikelyStale, EventLeaseExpired, EventBreaker, EventWatchTriggered, EventWatchExpired, EventUnblocked, EventReviewPassed, EventVerifierDown, EventIntakeFailed, EventLoginBlocked, EventVerifyUnverifiable:
		// Verify, lease expiry, breakers, watches, blocker wakeups, passed
		// review notices, a close verifier that cannot run, a task intake
		// gave up on, and a blocked login helper can apply outside the
		// active-thread set.
		kind = eventTaskClosed
	case EventReviewNeeded:
		kind = "review_needed"
	case EventReviewFeedback:
		kind = "review_feedback"
	case EventOrphanFinish:
		// Orphan finisher notices can apply to open or in_progress agentless
		// tasks and clear once the task closes or a live agent picks it up.
		kind = "orphan_finish"
	case EventScheduleCreated, EventScheduleDue:
		// Standing schedule notices apply to open scheduled tasks and clear
		// once dispatched (non-open / live agent) or closed.
		kind = "schedule_open"
	case EventNeedsYou:
		kind = "needs_you" // legacy: either a task question or an agent prompt
	case EventAgentGone:
		kind = "agent_gone"
	case EventFailing:
		kind = "checks_failing"
	case EventReady:
		kind = "ready_to_merge"
	case EventReadyForReview:
		kind = "ready_for_review"
	case EventReviewBump:
		kind = "review_bump"
	case EventUnsafeAutoMerge:
		kind = "unsafe_auto_merge"
	case EventQuotaWait:
		kind = eventQuotaWaitCondition
	}
	if e.Task == "" {
		kind = "manual" // e.g. the global lease-expired notice
	}
	return &InboxCondition{Kind: kind, Task: e.Task}
}

func eventCondition(t Thread, kind EventKind) *InboxCondition {
	c := defaultInboxCondition(Event{Kind: kind, Task: t.Task.ID})
	switch kind {
	case EventNeedsYou:
		switch {
		case t.Prompt != nil:
			c.Kind, c.Key = "prompt", t.Prompt.Hash
		case t.Agent != nil && t.Agent.Status == "blocked":
			c.Kind = "agent_blocked"
		default:
			c.Kind, c.Key = "needs_me", asked(t.Task)
		}
	case EventFailing, EventReady, EventReadyForReview, EventReviewBump, EventUnsafeAutoMerge:
		c.Key = inboxPRKey(t)
	}
	return c
}

func inboxPRKey(t Thread) string {
	if t.PR == nil {
		return ""
	}
	return fmt.Sprintf("%s#%d@%s", t.PR.URL, t.PR.Number, t.PR.HeadSHA)
}

// inboxObsolete only uses a successful, complete active-thread observation.
// Unknown prompt/PR detail is not evidence of resolution. This deliberately
// does not classify a view: it tests the specific cause recorded on the item.
func inboxObsolete(it InboxItem, active map[string]Thread) bool {
	c := it.Clears
	if c == nil {
		c = defaultInboxCondition(it.Event)
	}
	if c.Kind == "manual" || it.Task == "" {
		return false
	}
	if c.Task != it.Task {
		return false // malformed metadata is not evidence of resolution
	}
	t, ok := active[it.Task]
	if isTaskClosedKind(c.Kind) {
		return ok && t.Task.Status == StatusClosed
	}
	if c.Kind == "unblocked_dispatch" {
		return ok && (t.Task.Status == StatusClosed || t.Agent != nil || (t.Task.Status != StatusOpen && t.Task.Status != StatusBlocked))
	}
	if c.Kind == "orphan_finish" {
		return ok && (t.Task.Status == StatusClosed || t.Agent != nil)
	}
	if c.Kind == "schedule_open" {
		return ok && (t.Task.Status == StatusClosed || t.Agent != nil || t.Task.Status != StatusOpen)
	}
	if c.Kind == "review_needed" {
		if ok && (t.Task.Status == StatusClosed || t.Task.Status == StatusNeedsMe) {
			return true
		}
		if loop, found, err := loadReviewLoop(it.Task); err == nil && found {
			if loop.State == reviewStateEscalated {
				return true
			}
			if c.Key != "" && (loop.LastHeadSHA == c.Key || loop.PassedHeadSHA == c.Key) &&
				(loop.State == reviewStatePending || loop.State == reviewStateApproved || loop.State == reviewStateChanges) {
				return true
			}
		}
		return false
	}
	if c.Kind == inboxReviewOrphaned {
		// An orphaned round clears once it is handed to another reviewer,
		// decided, or superseded by a later round. A needs_me implementer
		// keeps it: that is often exactly the task waiting on the verdict.
		if ok && t.Task.Status == StatusClosed {
			return true
		}
		loop, found, err := loadReviewLoop(it.Task)
		if err != nil {
			return false
		}
		if !found {
			return true
		}
		r, rev, pending := pendingReviewRound(loop)
		return !pending || reviewOrphanKey(r.HeadSHA, rev) != c.Key
	}
	if c.Kind == "review_feedback" {
		if ok && (t.Task.Status == StatusClosed || t.Task.Status == StatusNeedsMe) {
			return true
		}
		if loop, found, err := loadReviewLoop(it.Task); err == nil && found {
			if loop.State == reviewStateEscalated || loop.State == reviewStateApproved {
				return true
			}
			if c.Key != "" && loop.LastHeadSHA != "" && loop.LastHeadSHA != c.Key {
				return true
			}
		}
		return false
	}
	if !ok || (t.Task.Status != StatusInProgress && t.Task.Status != StatusNeedsMe && t.Task.Status != StatusBlocked) {
		return true
	}
	blocked := t.Agent != nil && t.Agent.Status == "blocked"
	switch c.Kind {
	case "needs_you":
		return t.Task.Status != StatusNeedsMe && !t.AgentUnknown && !blocked
	case "needs_me":
		return t.Task.Status != StatusNeedsMe || (!t.HeldWake && c.Key != "" && c.Key != asked(t.Task))
	case "agent_blocked":
		return !t.AgentUnknown && !blocked
	case "prompt":
		return !t.AgentUnknown && (!blocked || (t.Prompt != nil && c.Key != "" && c.Key != t.Prompt.Hash))
	case eventQuotaWaitCondition:
		return t.Task.Status != StatusInProgress || (t.Agent != nil && t.Agent.Status == "working") || (t.Turn != nil && c.Key != "" && t.Turn.ID != c.Key)
	case "agent_gone":
		return t.Agent != nil
	case "checks_failing", "ready_to_merge":
		if t.PR == nil {
			return false
		}
		if t.PR.State != "OPEN" || (c.Key != "" && c.Key != inboxPRKey(t)) {
			return true
		}
		if c.Kind == "checks_failing" {
			return len(t.Checks.Failing) == 0
		}
		// Readiness can flicker while GitHub recomputes checks/gates. The
		// ticker announces it once per head, so retain that observation
		// until its resource changes or a human decision supersedes it.
		return t.Task.Status == StatusNeedsMe
	case "ready_for_review", "review_bump":
		if t.PR == nil {
			return false
		}
		if t.PR.State != "OPEN" || (c.Key != "" && c.Key != inboxPRKey(t)) {
			return true
		}
		if t.Task.Status == StatusNeedsMe || t.PR.IsDraft || t.PR.ReviewDecision != "REVIEW_REQUIRED" {
			return true
		}
		if len(t.Checks.Failing) > 0 || t.PR.MergeState == "DIRTY" || t.PR.Mergeable == "CONFLICTING" {
			return true
		}
		if t.PR.Gate != nil && t.PR.Gate.Head == t.PR.HeadSHA && (t.PR.Gate.OpenThreads > 0 || t.PR.Gate.MoreThreads) {
			return true
		}
		return false
	case "unsafe_auto_merge":
		if t.PR == nil {
			return false
		}
		if t.PR.State != "OPEN" || (c.Key != "" && c.Key != inboxPRKey(t)) {
			return true
		}
		return unsafeAutoKey(t) == ""
	}
	return false
}

func reconcileInbox(threads []Thread, show func(string) (Task, error)) error {
	items, err := readInbox()
	if err != nil {
		return err
	}
	_, err = inboxDoneFiles(obsoleteInboxFiles(items, threads, show))
	return err
}

// obsoleteInboxFiles is the files of items whose recorded cause is gone, by
// inboxObsolete against this tick's threads. The delegated desk inbox
// (deskevents.go) clears its decisions by these same rules.
func obsoleteInboxFiles(items []InboxItem, threads []Thread, show func(string) (Task, error)) []string {
	active := make(map[string]Thread, len(threads))
	for _, th := range threads {
		active[th.Task.ID] = th
	}
	// Only notices raised outside the thread lifecycle need an extra Tasks
	// read. Cache failures too: unavailable truth must not archive evidence.
	looked := map[string]bool{}
	var files []string
	for _, it := range items {
		c := it.Clears
		if c == nil {
			c = defaultInboxCondition(it.Event)
		}
		if _, known := active[it.Task]; !known && (isTaskClosedKind(c.Kind) || c.Kind == "orphan_finish" || c.Kind == "unblocked_dispatch" || c.Kind == "schedule_open" || c.Kind == "review_needed" || c.Kind == inboxReviewOrphaned || c.Kind == "review_feedback") && show != nil && !looked[it.Task] {
			looked[it.Task] = true
			if b, err := show(it.Task); err == nil && b.ID == it.Task {
				active[it.Task] = Thread{Task: b}
			}
		}
		if inboxObsolete(it, active) {
			files = append(files, it.File)
		}
	}
	return files
}

// inboxDoneFiles archives exactly the displayed files. Empty means none, and
// a new item for the same task arriving after rendering is never selected.
func inboxDoneFiles(files []string) (int, error) {
	for _, file := range files {
		if file == "" || file == "." || filepath.Base(file) != file {
			return 0, fmt.Errorf("invalid inbox filename %q", file)
		}
	}
	items, err := readInbox()
	if err != nil {
		return 0, err
	}
	want := make(map[string]bool, len(files))
	for _, file := range files {
		want[file] = true
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return 0, err
	} else if ok {
		var archiveIDs []string
		for _, it := range items {
			if !want[it.File] || headlessOwned(it.Task) {
				continue // verifier-owned events require verified outcomes
			}
			archiveIDs = append(archiveIDs, it.File)
		}
		if len(archiveIDs) == 0 {
			return 0, nil
		}
		return rt.ops.ArchiveInbox(context.Background(), archiveIDs)
	}
	n := 0
	var errs []error
	for _, it := range items {
		if !want[it.File] || headlessOwned(it.Task) {
			continue // verifier-owned events require verified outcomes
		}
		done := filepath.Join(inboxDir(), "done")
		if err := os.MkdirAll(done, 0700); err != nil {
			return n, err
		}
		if err := os.Rename(filepath.Join(inboxDir(), it.File), filepath.Join(done, it.File)); err == nil {
			n++
		} else if !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

const (
	questionKindNeedsMe = "needs_me"
	questionKindPrompt  = "prompt"
)

// InboxQuestion is one live decision waiting on a human: either a worker's
// parseable approval prompt or a needs_me task's OPTIONS question.
// Pointer fields omit omitempty so JSON always emits explicit nulls.
type InboxQuestion struct {
	Task           string                `json:"bead"` // compat: phase B (#434)
	Kind           string                `json:"kind"`
	Question       string                `json:"question"`
	Recommendation *int                  `json:"recommendation"`
	Options        []InboxQuestionOption `json:"options"`
	Stop           string                `json:"stop,omitempty"`
	TaskStatus     string                `json:"bead_status"` // compat: phase B (#434)
	Hash           *string               `json:"hash"`
	Expires        *string               `json:"expires"`
	// HeldUntil is when a routine question held for a decision batch goes
	// out in one ([decisions] batch_at, decision_batch.go); absent otherwise.
	HeldUntil *string `json:"held_until,omitempty"`
}

// InboxQuestionOption is one numbered choice of an InboxQuestion.
type InboxQuestionOption struct {
	N     int    `json:"n"`
	Label string `json:"label"`
}

type inboxQuestionsEnv struct {
	cfg     Config
	active  func() ([]Task, error)
	agents  func(host string) ([]Agent, error)
	prompt  promptEnv
	state   func() TickerState
	snoozes func() SnoozeState
	now     func() time.Time
	warnf   func(format string, args ...any)
}

func liveInboxQuestionsEnv(cfg Config, h Herdr, errOut io.Writer) inboxQuestionsEnv {
	hh := h.on(cfg.coordSocket())
	return inboxQuestionsEnv{
		cfg:    cfg,
		active: Tasks{}.Active,
		agents: func(host string) ([]Agent, error) {
			if host != localHost {
				hc, ok := cfg.host(host)
				if !ok || !hc.enabled() {
					return nil, fmt.Errorf("host %q is not configured or enabled", host)
				}
			}
			return cfg.herdrOn(hh, host).Agents()
		},
		prompt:  livePromptEnv(cfg, hh),
		state:   loadState,
		snoozes: loadSnoozeState,
		now:     time.Now,
		warnf: func(format string, args ...any) {
			if errOut != nil {
				fmt.Fprintf(errOut, format+"\n", args...)
			}
		},
	}
}

// inboxQuestions gathers the two live question sources — parseable worker
// approval prompts and live needs_me OPTIONS questions — without minting tap
// links or modifying inbox state. RUN: tasks and already-answered questions
// never appear.
func inboxQuestions(env inboxQuestionsEnv) ([]InboxQuestion, error) {
	tasks, err := env.active()
	if err != nil {
		return nil, err
	}
	out := make([]InboxQuestion, 0)
	if len(tasks) == 0 {
		return out, nil
	}
	var st TickerState
	if env.state != nil {
		st = env.state()
	}
	var snoozes SnoozeState
	if env.snoozes != nil {
		snoozes = env.snoozes()
	} else {
		snoozes = loadSnoozeState()
	}
	now := time.Now()
	if env.now != nil {
		now = env.now()
	}
	batch := loadDecisionBatchView(env.cfg.Decisions, now) // decision_batch.go
	hostSeen := map[string]bool{}
	var hosts []string
	for _, b := range tasks {
		host := taskHost(b)
		if host == "" {
			host = localHost
		}
		if !hostSeen[host] {
			hostSeen[host] = true
			hosts = append(hosts, host)
		}
	}
	sort.Strings(hosts)
	byHost := make(map[string]map[string]Agent, len(hosts))
	if env.agents != nil {
		for _, host := range hosts {
			list, err := env.agents(host)
			if err != nil {
				if env.warnf != nil {
					env.warnf("quartermaster: list agents on %s: %v", host, err)
				}
				continue
			}
			m := make(map[string]Agent, len(list))
			for _, a := range list {
				if a.Name != "" {
					m[a.Name] = a
				}
			}
			byHost[host] = m
		}
	}
	for _, b := range tasks {
		host := taskHost(b)
		if host == "" {
			host = localHost
		}
		var a *Agent
		if ag, ok := byHost[host][agentName(b.ID)]; ok {
			agCopy := ag
			a = &agCopy
		}
		th := restoreThreadEvidence(Thread{Task: b, Agent: a}, st.Threads[b.ID]).derive()
		if runCommand(th) != "" {
			continue
		}
		if a != nil && a.Status == "blocked" {
			if p, err := readAgentPrompt(env.prompt, host, a); err == nil {
				out = append(out, promptInboxQuestion(b, p))
				continue
			}
		}
		if q, ok := liveQuestion(th); ok {
			if parked, _, _ := classifyNeedsYou(env.cfg, th, snoozes, now); parked {
				continue
			}
			iq := needsMeInboxQuestion(b, q)
			if at, held := batch.heldUntil(b, a != nil && a.Status == "blocked"); held {
				v := at.Format(time.RFC3339)
				iq.HeldUntil = &v
			}
			out = append(out, iq)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Task < out[j].Task })
	return out, nil
}

func promptInboxQuestion(b Task, p ApprovalPrompt) InboxQuestion {
	h := p.Hash
	return InboxQuestion{
		Task:       b.ID,
		Kind:       questionKindPrompt,
		Question:   promptQuestionText(p),
		Options:    questionOptions(p.Options),
		TaskStatus: b.Status,
		Hash:       &h,
	}
}

func needsMeInboxQuestion(b Task, q NeedsMeQuestion) InboxQuestion {
	// Hash stays nil for needs_me: its hash lives only bound inside signed
	// tap tokens, never exposed as an --expect equivalent here.
	return InboxQuestion{
		Task:           b.ID,
		Kind:           questionKindNeedsMe,
		Question:       strings.Join(q.Lines, "\n"),
		Recommendation: q.recommendation(),
		Options:        questionOptions(q.Options),
		Stop:           q.stopReason(),
		TaskStatus:     b.Status,
	}
}

// promptQuestionText formats a parsed approval prompt's header lines without
// dropping the actual command behind a tool description or truncating it.
func promptQuestionText(p ApprovalPrompt) string {
	var lines []string
	for _, l := range p.Lines {
		if !strings.HasPrefix(l, "Tip:") {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		lines = p.Lines
	}
	if len(lines) == 0 {
		return p.Summary()
	}
	return strings.Join(lines, "\n")
}

func questionOptions(opts []PromptOption) []InboxQuestionOption {
	out := make([]InboxQuestionOption, len(opts))
	for i, o := range opts {
		out[i] = InboxQuestionOption{N: o.Number, Label: o.Label}
	}
	return out
}

func writeInboxQuestions(w io.Writer, qs []InboxQuestion, asJSON bool) error {
	if qs == nil {
		qs = []InboxQuestion{}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(qs)
	}
	if len(qs) == 0 {
		_, err := fmt.Fprintln(w, "(none)")
		return err
	}
	for _, q := range qs {
		meta := []string{q.Kind}
		if q.Hash != nil {
			meta = append(meta, *q.Hash)
		}
		if q.Stop != "" {
			meta = append(meta, "stop line: "+q.Stop)
		}
		if q.Recommendation != nil {
			meta = append(meta, fmt.Sprintf("rec %d", *q.Recommendation))
		}
		if q.HeldUntil != nil {
			if at, err := time.Parse(time.RFC3339, *q.HeldUntil); err == nil {
				meta = append(meta, heldUntilLabel(at, time.Now()))
			}
		}
		opts := make([]string, len(q.Options))
		for i, o := range q.Options {
			opts[i] = fmt.Sprintf("%d %s", o.N, shortTitle(o.Label, 50))
		}
		if _, err := fmt.Fprintf(w, "- %s [%s] %s (%s)\n", q.Task, strings.Join(meta, " · "), shortTitle(q.Question, 140), strings.Join(opts, " · ")); err != nil {
			return err
		}
	}
	return nil
}

func inboxCmd(cfg Config, h Herdr, pos []string, questions, asJSON bool, out, errOut io.Writer) error {
	if questions {
		if len(pos) != 0 {
			return errors.New("usage: quartermaster inbox --questions [--json]")
		}
		qs, err := inboxQuestions(liveInboxQuestionsEnv(cfg, h, errOut))
		if err != nil {
			return err
		}
		return writeInboxQuestions(out, qs, asJSON)
	}
	if asJSON {
		return errors.New("--json applies to `quartermaster inbox --questions`, not `inbox done`")
	}
	if len(pos) == 0 || pos[0] != "done" {
		return errors.New("usage: quartermaster inbox done [<task>|<file>...] | quartermaster inbox --questions [--json]")
	}
	n, err := inboxDone(pos[1:])
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%d item(s) marked done\n", n)
	return nil
}

// `quartermaster inbox`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "inbox", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		return inboxCmd(cfg, h, pos, *g.questionsFlag, *g.jsonFlag, os.Stdout, os.Stderr)
	}})
}
