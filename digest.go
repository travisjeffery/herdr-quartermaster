package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Section is where a task sits in the digest. The order is the digest's order:
// what needs the user first, the backlog last.
type Section int

const (
	SecNeedsYou Section = iota
	SecWaiting
	SecBlocked
	SecInProgress
	SecReady
	SecBacklog
	SecMerged
	SecRollingOut
)

var sectionNames = map[Section]string{
	SecNeedsYou:   "Needs you",
	SecWaiting:    "Waiting on review/merge",
	SecBlocked:    "Blocked",
	SecInProgress: "In progress",
	SecReady:      "Ready / next",
	SecBacklog:    "Backlog",
	SecMerged:     "Merged / closing up",
	SecRollingOut: "Rolling out",
}

func (s Section) String() string { return sectionNames[s] }

// How long a task may go without an update before the digest calls it stale.
const (
	staleNeedsYou   = 4 * time.Hour
	staleInProgress = 24 * time.Hour
	staleBlocked    = 7 * 24 * time.Hour
)

// How much of a list the human digest shows before the rest becomes a
// count. The decision, and the real digests behind it, are in
// docs/design/task-authority.md ("How much the digest says"): what needs
// the operator is never capped away, an outcome or an exception gets a
// line, and routine work gets a count and a short list of titles. These
// caps are the short list. --json, the journal and the task store keep
// every item, so nothing capped here is lost.
const (
	// digestGroupTop caps one group of change lines, and one section's
	// exceptions, in digest.md.
	digestGroupTop = 8
	// digestClosedTitles is how many closed tasks the digest names.
	digestClosedTitles = 8
	// digestSmallList is a section small enough to show whole. Past it the
	// section shows its exceptions (stale work, mostly) and counts the
	// rest, because a hundred healthy rows an hour is not a snapshot
	// anyone reads.
	digestSmallList = 10
	// digestReadyTop is how many ready tasks the digest lists.
	digestReadyTop = 5
)

// notedPRCap caps the PRs looked up per task: the latest ones its notes link.
const notedPRCap = 5

// DigestPR is a PR as the digest needs it: one GraphQL query answers all of
// them, so it carries the check rollup rather than every check.
type DigestPR struct {
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	State          string    `json:"state"`
	IsDraft        bool      `json:"isDraft,omitempty"`
	ReviewDecision string    `json:"reviewDecision,omitempty"`
	HeadSHA        string    `json:"headRefOid,omitempty"`
	MergeState     string    `json:"mergeStateStatus,omitempty"`
	Mergeable      string    `json:"mergeable,omitempty"` // MERGEABLE, CONFLICTING or UNKNOWN
	MergedAt       time.Time `json:"mergedAt,omitzero"`
	Checks         string    `json:"checks,omitempty"` // SUCCESS, FAILURE, ERROR, PENDING, EXPECTED or ""
}

// DigestItem is one task's line in the digest.
type DigestItem struct {
	State        ThreadState
	Task         Task
	Section      Section
	PR           *DigestPR
	OpenPRs      int
	Blockers     []string // non-closed tasks blocking this one, "id (status)"
	Agent        string   // its herdr agent's status, "" without one
	Linear       string
	Stale        bool
	Parked       bool
	ParkedReason string
	parkedKind   string
	SnoozedUntil time.Time
	OutboxDelta  string
	DayCount     int
	StillWaiting string
	// ExpiresAt is when the task expires unless touched; zero when it is
	// not on notice (backlog.go). NoticeSince is when it went on notice.
	ExpiresAt   time.Time
	NoticeSince time.Time
}

type Digest struct {
	At time.Time
	// Since is when the last digest ran, so a folded list can point at a
	// report that covers the same window. Zero on a first digest.
	Since    time.Time
	Sections map[Section][]DigestItem
	Warnings []string
	Total    int
	// Auto is the AUTO: steps taken since the last digest.
	Auto []autoStep
	// ChangeItems is every change since the last digest, one per event,
	// automatic steps included. It is the full-fidelity record: --json
	// prints its lines, and the outbox keys a delivery on each line, so
	// folding for people happens only when rendering and can never lose
	// or re-send an event.
	ChangeItems []digestChange
	// PreSurfaceResolved lists non-guarded waiting items cleared on live
	// re-check right before surfacing.
	PreSurfaceResolved []PreSurfaceNote
	// HeldChanges are change lines an interrupted delivery may or may not
	// have sent: listed here, never sent again until reconciled
	// (outbox_intent.go).
	HeldChanges []string
	// Expired are the tasks that expired since the last digest, and
	// Expiring every task on notice, soonest first (backlog.go). The
	// changes fold each into one line; the JSON lists them in full.
	Expired  []Task
	Expiring []DigestItem
	// Backups is the one quiet line for routine physical-backup success
	// since the last digest. Exceptions don't come through here; they're
	// warnings, at the top, until a run fixes them.
	Backups string
	// backupWarningChanged says the backup warnings aren't the ones the
	// last digest already showed, which is what earns a notification.
	backupWarningChanged bool
}

// digestState is what the digest remembers between runs: each task's section,
// to tell what moved, and each PR, to tell what went green, got approved or
// merged. A merged PR never changes again, so it is not looked up again.
type digestState struct {
	At    time.Time           `json:"at"`
	Tasks map[string]Section  `json:"beads"` // compat: phase B (#434)
	PRs   map[string]DigestPR `json:"prs"`
	// Auto is how many AUTO: notes each open task had, to tell which steps
	// its worker took without the operator since.
	Auto map[string]int `json:"auto,omitempty"`
	// PreSurfaceCleared tracks still-open tasks cleared by pre-surface live
	// re-check so subsequent digests do not re-emit "needs you:" changes while
	// still re-alerting if a real human wait later appears.
	PreSurfaceCleared map[string]bool `json:"presurface_cleared,omitempty"`
	// BackupWarnings are the physical-backup warnings the last digest
	// showed, so a standing failure stays loud in the file without
	// interrupting every hour with the same line.
	BackupWarnings []string `json:"backup_warnings,omitempty"`
}

func digestPath() string      { return filepath.Join(stateDir(), "digest.md") }
func digestStatePath() string { return filepath.Join(stateDir(), "digest-state.json") }

func loadDigestState() digestState {
	var s digestState
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		sst, found, lerr := rt.ops.LoadDigestState(context.Background())
		if lerr == nil && found {
			if conv, cerr := storeConvert[digestState](sst); cerr == nil {
				return conv
			}
		}
		return s
	} else if err != nil {
		return s
	}
	if b, err := os.ReadFile(digestStatePath()); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func saveDigestState(s digestState) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sst, cerr := storeConvert[store.DigestState](s)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveDigestState(context.Background(), sst)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(digestStatePath(), b)
}

// digestInputs is everything a digest is built from, read once per run.
type digestInputs struct {
	ticker  TickerState
	snoozes SnoozeState
	cfg     Config
	open    []Task // every task that isn't closed
	closed  []Task // tasks closed since the last digest
	agents  map[string]Agent
	prs     map[string]DigestPR // by URL
	branch  map[string]string   // task id → the PR URL the ticker found on its branch
	// journal are the journal records since the last digest, for what it
	// mentions once (the Layer 2 questions retired since).
	journal []journalRecord
	// notices are the tasks on notice to expire (backlog.go).
	notices map[string]BacklogNotice
	// backups is the quiet routine line, and backupWarnings the
	// exceptions, from the recorded backup health.
	backups        string
	backupWarnings []string

	asked, queries int // PRs looked up on GitHub, and the GraphQL queries that took
}

// digestEnv is the outside world, so a test can build a digest from fixtures.
type digestEnv struct {
	cfg       Config
	open      func() ([]Task, error)
	closed    func(since time.Time) ([]Task, error)
	agents    func() ([]Agent, error)
	ticker    func() TickerState
	snoozes   func() SnoozeState
	lookup    func(urls []string) (map[string]DigestPR, int, error)
	show      func(id string) (Task, error)
	lookupRun func(repo, id string) (Run, error)
	// journal reads the journal since a time; nil reads nothing.
	journal func(since time.Time) ([]journalRecord, error)
	// notices reads the backlog's notices; nil reads none.
	notices func() map[string]BacklogNotice
	// backups reads the recorded physical-backup health against the
	// last digest's time; nil reads none.
	backups func(since time.Time) (string, []string)
}

func liveDigestEnv(cfg Config) digestEnv {
	gh := GH{repo: cfg.Repo}
	return digestEnv{
		cfg:  cfg,
		open: func() ([]Task, error) { return Tasks{}.list() },
		closed: func(since time.Time) ([]Task, error) {
			return Tasks{}.list("--status", StatusClosed, "--closed-after", since.UTC().Format(time.RFC3339))
		},
		agents:    newHerdr().on(cfg.coordSocket()).Agents,
		ticker:    loadState,
		snoozes:   loadSnoozeState,
		lookup:    gh.DigestPRs,
		show:      Tasks{}.Show,
		lookupRun: gh.RunView,
		journal:   readJournal,
		notices:   loadBacklogNotices,
		backups: func(since time.Time) (string, []string) {
			return storeBackupDigestLines(stateDir(), since, time.Now())
		},
	}
}

// gatherDigest reads tasks, agents and the ticker's state at once, then asks
// GitHub about the PRs that active tasks link and that aren't already known to
// have merged or closed.
func gatherDigest(env digestEnv, prev digestState) (digestInputs, []string, error) {
	var in digestInputs
	var warnings []string
	var openErr, closedErr, agentErr error
	var agents []Agent
	var st TickerState
	var wg sync.WaitGroup
	wg.Go(func() { in.open, openErr = env.open() })
	if !prev.At.IsZero() {
		wg.Go(func() { in.closed, closedErr = env.closed(prev.At) })
	}
	wg.Go(func() { agents, agentErr = env.agents() })
	wg.Go(func() { st = env.ticker() })
	wg.Wait()
	in.ticker, in.cfg = st, env.cfg
	if env.notices != nil {
		in.notices = env.notices()
	}
	if env.snoozes != nil {
		in.snoozes = env.snoozes()
	} else {
		in.snoozes = loadSnoozeState()
	}
	if openErr != nil {
		return in, nil, openErr
	}
	if closedErr != nil {
		warnings = append(warnings, "closed tasks: "+closedErr.Error())
	}
	if agentErr != nil {
		warnings = append(warnings, "herdr agents: "+agentErr.Error())
	}
	if env.journal != nil && !prev.At.IsZero() {
		if recs, err := env.journal(prev.At); err != nil {
			warnings = append(warnings, "journal: "+err.Error())
		} else {
			in.journal = recs
		}
	}
	if env.backups != nil {
		in.backups, in.backupWarnings = env.backups(prev.At)
		warnings = append(warnings, in.backupWarnings...)
	}
	in.agents = map[string]Agent{}
	for _, a := range agents {
		if a.Name != "" {
			in.agents[a.Name] = a
		}
	}
	in.branch = map[string]string{}
	for id, pr := range st.PRs {
		if pr.URL != "" {
			in.branch[id] = pr.URL
		}
	}

	in.prs = map[string]DigestPR{}
	var ask []string
	for _, u := range digestPRURLs(in.open, in.branch) {
		// A merged or closed PR is done changing; a reopened one is rare
		// enough to wait for the ticker.
		if pr, ok := prev.PRs[u]; ok && (pr.State == "MERGED" || pr.State == "CLOSED") {
			in.prs[u] = pr
			continue
		}
		ask = append(ask, u)
	}
	if len(ask) > 0 {
		got, queries, err := env.lookup(ask)
		in.asked, in.queries = len(ask), queries
		if err != nil {
			warnings = append(warnings, "GitHub: "+err.Error()+"; PR states are from the last digest")
			for _, u := range ask {
				if pr, ok := prev.PRs[u]; ok {
					in.prs[u] = pr
				}
			}
		}
		for u, pr := range got {
			in.prs[u] = pr
		}
	}
	return in, warnings, nil
}

// taskPRURLs are the PRs a task may be delivered through, best guess first:
// the one on its branch, then the ones its notes link, latest first.
func taskPRURLs(b Task, branch map[string]string) []string {
	var out []string
	if u := branch[b.ID]; u != "" {
		out = append(out, u)
	}
	noted := NotedPRs(b.Notes)
	for i := len(noted) - 1; i >= 0 && len(noted)-i <= notedPRCap; i-- {
		out = append(out, noted[i])
	}
	return dedupe(out)
}

// digestPRURLs are the PRs worth asking GitHub about: only an active task's
// PR changes which section it is in.
func digestPRURLs(tasks []Task, branch map[string]string) []string {
	var out []string
	for _, b := range tasks {
		if b.Status == StatusInProgress || b.Status == StatusNeedsMe || b.Status == StatusBlocked {
			out = append(out, taskPRURLs(b, branch)...)
		}
	}
	return dedupe(out)
}

// pickPR adapts the digest's light observations to the common selector.
func pickPR(urls []string, prs map[string]DigestPR) (*DigestPR, int) {
	var candidates []PR
	for _, u := range urls {
		if pr, ok := prs[u]; ok {
			candidates = append(candidates, pr.observation(PR{}))
		}
	}
	selected := selectPR(candidates)
	if selected.PR == nil {
		return nil, selected.Open
	}
	pr := prs[selected.PR.URL]
	return &pr, selected.Open
}

// digestObservation renders a full ticker observation in the digest, including
// when its separate GitHub lookup is unavailable.
func digestObservation(p PR) DigestPR {
	return digestObservationWith(p, nil)
}

func digestObservationWith(p PR, ignore []string) DigestPR {
	d := DigestPR{Number: p.Number, URL: p.URL, State: p.State, MergedAt: p.MergedAt,
		IsDraft: p.IsDraft, HeadSHA: p.HeadSHA, MergeState: p.MergeState, ReviewDecision: p.ReviewDecision}
	c := summarizeChecksWith(p.Checks, ignore)
	switch {
	case len(c.Failing) > 0:
		d.Checks = "FAILURE"
	case c.Pending > 0:
		d.Checks = "PENDING"
	case c.Passing > 0:
		d.Checks = "SUCCESS"
	}
	return d
}

// observation refreshes light fields without inventing merge eligibility.
// Detailed policy/review evidence is usable only for the same known head.
func (p DigestPR) observation(cached PR) PR {
	pr := PR{}
	if p.HeadSHA != "" && p.HeadSHA == cached.HeadSHA && p.URL == cached.URL {
		pr = cached
	}
	pr.Number, pr.URL, pr.State = p.Number, p.URL, p.State
	pr.IsDraft, pr.ReviewDecision, pr.MergedAt = p.IsDraft, p.ReviewDecision, p.MergedAt
	pr.HeadSHA, pr.MergeState = p.HeadSHA, p.MergeState
	pr.Checks = nil
	if p.Checks != "" {
		pr.Checks = []Check{{Name: "checks", State: p.Checks}}
	}
	return pr
}

// sectionFor is a coarser presentation of the same state as the sidebar.
func sectionFor(s ThreadState) Section {
	switch s.Kind {
	case ThreadWaiting:
		return SecNeedsYou
	case ThreadDelivering:
		return SecWaiting
	case ThreadMerged:
		if s.RollingOut {
			return SecRollingOut
		}
		return SecMerged
	case ThreadBlocked:
		return SecBlocked
	case ThreadQueued:
		if s.Next {
			return SecReady
		}
		return SecBacklog
	default:
		return SecInProgress
	}
}

// buildDigest sorts every open task into its section and notes what changed
// since prev. It returns the state to remember for the next run.
func buildDigest(in digestInputs, prev digestState, prefixes []string, now time.Time) (Digest, digestState) {
	cfg := in.cfg
	if len(prefixes) > 0 && len(cfg.LinearPrefixes) == 0 {
		cfg.LinearPrefixes = prefixes
	}
	return buildDigestFor(in, prev, cfg, now)
}

func buildDigestFor(in digestInputs, prev digestState, cfg Config, now time.Time) (Digest, digestState) {
	d := Digest{At: now, Since: prev.At, Sections: map[Section][]DigestItem{}, Total: len(in.open), Backups: in.backups,
		backupWarningChanged: len(in.backupWarnings) > 0 && !slices.Equal(in.backupWarnings, prev.BackupWarnings)}
	byID := map[string]Task{}
	for _, b := range in.open {
		byID[b.ID] = b
	}
	children := openChildCounts(in.open)
	next := digestState{At: now, Tasks: map[string]Section{}, PRs: map[string]DigestPR{}, Auto: map[string]int{}, BackupWarnings: in.backupWarnings}
	prOwner := map[string]string{}
	for _, b := range in.open {
		var blockers []string
		for _, dep := range b.Dependencies {
			if blk, ok := byID[dep.DependsOn]; ok && dep.Type == "blocks" {
				blockers = append(blockers, fmt.Sprintf("%s (%s)", blk.ID, blk.Status))
			}
		}
		th := threadFor(in.cfg, in.ticker, b, in.agents)
		th.Blockers = blockers
		th.OpenChildren = children[b.ID]
		urls := taskPRURLs(b, in.branch)
		// References to another thread's selected branch are not delivery.
		urls = slices.DeleteFunc(urls, func(u string) bool {
			for id, branch := range in.branch {
				if id != b.ID && branch == u {
					return true
				}
			}
			return false
		})
		var pr *DigestPR
		var open int
		if b.Status != StatusOpen || th.Agent != nil && (th.Agent.Status == "working" || th.Agent.Status == "blocked") {
			pr, open = pickPR(urls, in.prs)
			for _, u := range urls {
				if p, ok := in.prs[u]; ok {
					next.PRs[u] = p
					if _, taken := prOwner[u]; !taken {
						prOwner[u] = b.ID
					}
				}
			}
		}
		if pr == nil && th.PR != nil && b.Status != StatusOpen {
			fallback := digestObservationWith(*th.PR, in.cfg.IgnoreChecks)
			pr = &fallback
			if fallback.State == "OPEN" {
				open = 1
			}
			if fallback.URL != "" {
				next.PRs[fallback.URL], prOwner[fallback.URL] = fallback, b.ID
			}
		}
		if pr != nil {
			cached := PR{}
			if th.PR != nil {
				cached = *th.PR
			}
			observation := pr.observation(cached)
			th.PR, th.Checks = &observation, summarizeChecks(observation.Checks)
		}
		th = th.derive()
		state := th.derived()
		s := sectionFor(state)
		next.Tasks[b.ID] = s
		if n := len(autoNotes(b.Notes)); n > 0 {
			next.Auto[b.ID] = n
		}
		item := DigestItem{
			State: state, Task: b, Section: s, PR: pr, OpenPRs: open, Blockers: blockers, Agent: state.Agent,
			Linear: cfg.linearKey(b), Stale: state.stale(now),
		}
		if n, ok := backlogExpiringNotice(b, in.notices); ok {
			item.ExpiresAt, item.NoticeSince = n.ExpiresAt, n.Since
			d.Expiring = append(d.Expiring, item)
		}
		if s == SecNeedsYou {
			if parked, kind, until := classifyNeedsYou(in.cfg, th, in.snoozes, now); parked {
				item.Parked = true
				item.parkedKind = kind
				item.SnoozedUntil = until
				item.ParkedReason = formatParkedReason(kind, until, b.UpdatedAt, now)
			}
		}
		d.Sections[s] = append(d.Sections[s], item)
	}
	for s, items := range d.Sections {
		sort.SliceStable(items, func(i, j int) bool {
			if s == SecNeedsYou && items[i].Parked != items[j].Parked {
				return !items[i].Parked
			}
			a, b := items[i].Task, items[j].Task
			if a.Priority != b.Priority {
				return a.Priority < b.Priority
			}
			if s == SecBacklog || s == SecReady {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return a.UpdatedAt.Before(b.UpdatedAt)
		})
	}
	sort.SliceStable(d.Expiring, func(i, j int) bool { return d.Expiring[i].ExpiresAt.Before(d.Expiring[j].ExpiresAt) })
	d.Expired = expiredForDigest(in, prev, now, byID)
	d.ChangeItems = digestChangeItemsWithExpired(prev, next, byID, prOwner, in.closed, d.Expired)
	if line := noticeChangeLine(prev, d.Expiring); line != "" {
		d.ChangeItems = append(d.ChangeItems, digestChange{Kind: "on_notice", Line: line, Text: strings.TrimPrefix(line, "on notice: ")})
	}
	d.Auto = autoChanges(prev, append(slices.Clone(in.open), in.closed...))
	titles := map[string]string{}
	for _, b := range append(slices.Clone(in.open), in.closed...) {
		titles[b.ID] = b.Title
	}
	d.ChangeItems = append(d.ChangeItems, autoChangeItems(d.Auto, titles)...)
	if !prev.At.IsZero() {
		d.ChangeItems = append(d.ChangeItems, layer2RetiredItems(journalBetween(in.journal, prev.At, now))...)
	}
	return d, next
}

// journalBetween are the records of recs after from and not after to.
func journalBetween(recs []journalRecord, from, to time.Time) []journalRecord {
	var out []journalRecord
	for _, r := range recs {
		if r.At.After(from) && !r.At.After(to) {
			out = append(out, r)
		}
	}
	return out
}

// autoChanges are the AUTO: notes added since the last digest, so every step
// a worker took without the operator is in front of them once. Notes have no
// timestamps: what is new is what lies past the last count. The first digest
// has nothing to compare with, so it reports nothing.
func autoChanges(prev digestState, tasks []Task) []autoStep {
	if prev.At.IsZero() {
		return nil
	}
	var out []autoStep
	for _, b := range tasks {
		notes := autoNotes(b.Notes)
		if seen := prev.Auto[b.ID]; seen < len(notes) {
			for _, n := range notes[seen:] {
				out = append(out, autoStep{Task: b.ID, Note: n})
			}
		}
	}
	return out
}

// digestChange is one change since the last check: what happened, before
// any surface decides how much of it to say.
type digestChange struct {
	// Kind is needs_you, blocked, merged, pr_closed, checks_failing,
	// conflicts, changes_requested, checks_green, approved, closed,
	// expired, on_notice, attested, retired or auto.
	Kind string
	// Task is the task the change is about (a PR's owner for PR changes),
	// and Title that task's title where the digest knows it. A human line
	// leads with the title; the id is there to act on.
	Task  string
	Title string
	// Line is the full prose line --json carries and the outbox keys on;
	// Text is the line without its leading label. Detail is the part a
	// human line shortens rather than parsing back out of Line: an
	// automatic step's note, a retirement's question and reason.
	Line   string
	Text   string
	Detail string
	// Routine marks a step Quartermaster noted about its own bookkeeping
	// (a dispatch, a stop, a review request), or one noted under the old
	// dial's low classes. Routine steps become a count; a note nobody
	// recognizes is never routine, so a new kind of step shows up rather
	// than disappearing.
	Routine bool
}

// Changes is every change as its full line, for --json and the outbox.
func (d Digest) Changes() []string {
	return digestChangeLines(d.ChangeItems)
}

func digestChangeLines(items []digestChange) []string {
	if items == nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Line)
	}
	return out
}

// autoChangeItems is one change per automatic step. Unlike autoLines,
// which the on-request report uses, nothing folds here: folding is the
// renderer's job, and a count line as an event would make the outbox
// re-send every step in it whenever the count moved.
func autoChangeItems(steps []autoStep, titles map[string]string) []digestChange {
	var out []digestChange
	for _, s := range steps {
		note := oneLine(strings.TrimPrefix(autoTag.ReplaceAllString(s.Note, ""), "AUTO:"))
		it := digestChange{Kind: "auto", Task: s.Task, Title: titles[s.Task],
			Line: fmt.Sprintf("%s: %s", s.Task, note), Text: note, Detail: note,
			Routine: routineAutoStep(s.Note, note)}
		if line, ok := attestedCloseLine(s); ok {
			// A close the verifier could not check is an exception, not
			// a step: it keeps its own line wherever it is shown.
			it.Kind, it.Line, it.Text, it.Routine = "attested", line, line, false
			it.Detail = strings.TrimSpace(strings.TrimPrefix(line, s.Task))
		}
		out = append(out, it)
	}
	return out
}

// bookkeepingSteps are the notes Quartermaster writes about its own
// machinery, by the words each writer opens with. The state they describe
// is already in the digest as state — a dispatched worker is in progress,
// a stopped one is not — so the note itself is not news. A prompt or a
// question answered for the operator is deliberately absent: that is a
// decision, and it shows.
var bookkeepingSteps = []string{
	"dispatched ", "auto-dispatched chained rollout",
	"resumed saved pi-rpc", "resumed pi-rpc on ",
	"pi-rpc stop", "pi-rpc activate", "pi-rpc cancel",
	"pi-rpc steer attempt", "pi-rpc fork attempt",
	"pi control-socket steer", "completed offline RPC",
	"requested skeptical review", "woke idle worker after blocker cleared",
	"enrolled exact native worker", "reran failed CI jobs",
}

func routineAutoStep(note, text string) bool {
	// The dial made agents note routine steps too; its low classes are
	// bookkeeping by the same argument.
	if c := autoClass(note); c >= 0 && c <= 3 {
		return true
	}
	if strings.HasSuffix(text, " — quartermaster resume") ||
		strings.HasPrefix(text, "shifted ") && strings.Contains(text, "(shift #") {
		return true
	}
	for _, p := range bookkeepingSteps {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

func digestChangeItems(prev, next digestState, byID map[string]Task, prOwner map[string]string, closed []Task) []digestChange {
	return digestChangeItemsWithExpired(prev, next, byID, prOwner, closed, nil)
}

func digestChangeItemsWithExpired(prev, next digestState, byID map[string]Task, prOwner map[string]string, closed, expired []Task) []digestChange {
	if prev.At.IsZero() {
		return nil
	}
	var out []digestChange
	add := func(kind, task, label, text string) {
		out = append(out, digestChange{Kind: kind, Task: task, Title: byID[task].Title, Line: label + ": " + text, Text: text})
	}
	label := func(id string) string { return fmt.Sprintf("%s %s", id, shortTitle(byID[id].Title, 60)) }
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range next.Tasks {
			if !yield(id) {
				return
			}
		}
	})
	for _, id := range ids {
		s, was := next.Tasks[id], prev.Tasks[id]
		_, seen := prev.Tasks[id]
		switch {
		case s == SecNeedsYou && (!seen || was != SecNeedsYou):
			add("needs_you", id, "needs you", label(id))
		case s == SecBlocked && (!seen || was != SecBlocked):
			add("blocked", id, "blocked", label(id))
		}
	}
	urls := slices.Sorted(func(yield func(string) bool) {
		for u := range next.PRs {
			if !yield(u) {
				return
			}
		}
	})
	for _, u := range urls {
		pr, ok := next.PRs[u]
		old, known := prev.PRs[u]
		if !ok || !known {
			continue
		}
		ref := pr.name() + " (" + prOwner[u] + ")"
		addPR := func(kind, label string) {
			add(kind, prOwner[u], label, ref)
			out[len(out)-1].Detail = pr.name()
		}
		switch {
		case pr.State == "MERGED" && old.State != "MERGED":
			addPR("merged", "merged")
		case pr.State == "CLOSED" && old.State == "OPEN":
			addPR("pr_closed", "PR closed without merging")
		case pr.State == "OPEN":
			// A failure is a change in its own right, not only a state a
			// section happens to show: the digest folds healthy sections
			// into counts, so this line is what keeps a red PR visible.
			if failingChecks(pr.Checks) && !failingChecks(old.Checks) {
				addPR("checks_failing", "checks failing")
			}
			if pr.Mergeable == "CONFLICTING" && old.Mergeable != "CONFLICTING" {
				addPR("conflicts", "conflicts")
			}
			if pr.ReviewDecision == "CHANGES_REQUESTED" && old.ReviewDecision != "CHANGES_REQUESTED" {
				addPR("changes_requested", "changes requested")
			}
			if pr.Checks == "SUCCESS" && old.Checks != "SUCCESS" {
				addPR("checks_green", "checks green")
			}
			if pr.ReviewDecision == "APPROVED" && old.ReviewDecision != "APPROVED" {
				addPR("approved", "approved")
			}
		}
	}
	sort.SliceStable(closed, func(i, j int) bool { return closed[i].ClosedAt.Before(closed[j].ClosedAt) })
	var expiredFromClosed []Task
	for _, b := range closed {
		if isExpiredClose(b) {
			// Expiries are one line, however many there are.
			expiredFromClosed = append(expiredFromClosed, b)
			continue
		}
		text := fmt.Sprintf("%s %s", b.ID, shortTitle(b.Title, 60))
		if r := oneLine(b.CloseReason); r != "" {
			text += " — " + shortTitle(r, 80)
		}
		add("closed", b.ID, "closed", text)
		out[len(out)-1].Title = b.Title
		out[len(out)-1].Detail = oneLine(b.CloseReason)
	}
	if expired == nil {
		expired = expiredFromClosed
	} else {
		expired = slices.Clone(expired)
		sort.SliceStable(expired, func(i, j int) bool { return expired[i].ClosedAt.Before(expired[j].ClosedAt) })
	}
	if len(expired) > 0 {
		add("expired", "", "expired", expiredChangeText(expired))
	}
	return out
}

// expiredForDigest returns every task that expired since prev.At, including
// tasks that were reopened before the digest ran (recorded in the backlog
// journal).
func expiredForDigest(in digestInputs, prev digestState, now time.Time, byID map[string]Task) []Task {
	var out []Task
	seen := map[string]bool{}
	closedByID := map[string]Task{}
	for _, b := range in.closed {
		closedByID[b.ID] = b
		if isExpiredClose(b) {
			out = append(out, b)
			seen[b.ID] = true
		}
	}
	if !prev.At.IsZero() {
		for _, r := range journalBetween(in.journal, prev.At, now) {
			if r.Kind != journalBacklog || r.Action != backlogExpired || r.Task == "" || seen[r.Task] {
				continue
			}
			seen[r.Task] = true
			b, ok := byID[r.Task]
			if !ok {
				b, ok = closedByID[r.Task]
			}
			if !ok {
				b = Task{ID: r.Task, Title: journalExpiredTitle(r.Text)}
			}
			b.ClosedAt = r.At
			if reason := expiredCloseReasonFromNotes(b.Notes); reason != "" {
				b.CloseReason = reason
			} else {
				b.CloseReason = backlogExpiredPrefix + strings.TrimPrefix(strings.TrimSpace(r.Text), "expired ")
			}
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ClosedAt.Before(out[j].ClosedAt) })
	return out
}

func expiredCloseReasonFromNotes(notes string) string {
	lines := strings.Split(notes, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if after, ok := strings.CutPrefix(line, "Closed: "); ok {
			after = strings.TrimSpace(after)
			if strings.HasPrefix(after, backlogExpiredPrefix) {
				return after
			}
		}
	}
	return ""
}

func journalExpiredTitle(text string) string {
	start := strings.Index(text, "(")
	end := strings.LastIndex(text, "): ")
	if start >= 0 && end > start {
		return text[start+1 : end]
	}
	return ""
}

// expiredChangeText is the one line that stands for every task that expired
// since the last check: how many, the first few, and where the rest are.
func expiredChangeText(expired []Task) string {
	ids := make([]string, 0, 3)
	for _, b := range expired[:min(3, len(expired))] {
		ids = append(ids, b.ID)
	}
	list := strings.Join(ids, ", ")
	if more := len(expired) - len(ids); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("%d untouched %s closed on %s own (%s); `quartermaster backlog status` lists them, `quartermaster task reopen <id>` brings one back",
		len(expired), plural(len(expired), "task"), pluralPronoun(len(expired)), list)
}

func pluralPronoun(n int) string {
	if n == 1 {
		return "its"
	}
	return "their"
}

// noticeChangeLine is the one line for the tasks that went on notice since
// the last digest, "" when none did (or there is no last digest).
func noticeChangeLine(prev digestState, expiring []DigestItem) string {
	if prev.At.IsZero() {
		return ""
	}
	n := 0
	var first time.Time
	for _, it := range expiring {
		if it.NoticeSince.Before(prev.At) {
			continue
		}
		n++
		if first.IsZero() || it.ExpiresAt.Before(first) {
			first = it.ExpiresAt
		}
	}
	if n == 0 {
		return ""
	}
	verb := "expire from"
	if n == 1 {
		verb = "expires"
	}
	return fmt.Sprintf("on notice: %d untouched %s %s %s unless touched; `quartermaster backlog` lists them",
		n, plural(n, "task"), verb, first.Local().Format("Jan 2"))
}

func (pr DigestPR) name() string { return prName(PR{Number: pr.Number, URL: pr.URL}) }

func failingChecks(state string) bool { return state == "FAILURE" || state == "ERROR" }

func checksWord(state string) string {
	switch state {
	case "SUCCESS":
		return "checks green"
	case "FAILURE", "ERROR":
		return "checks failing"
	case "PENDING", "EXPECTED":
		return "checks running"
	}
	return "no checks"
}

func reviewWord(decision string) string {
	switch decision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes requested"
	case "REVIEW_REQUIRED":
		return "review required"
	}
	return "no review required"
}

// prLine is a PR's state in a few words.
func prLine(pr *DigestPR, open int) string {
	switch pr.State {
	case "MERGED":
		return pr.name() + " merged"
	case "CLOSED":
		return pr.name() + " closed"
	}
	parts := []string{pr.name()}
	if pr.IsDraft {
		parts = append(parts, "draft")
	}
	if pr.Mergeable == "CONFLICTING" {
		parts = append(parts, "conflicts")
	}
	parts = append(parts, checksWord(pr.Checks), reviewWord(pr.ReviewDecision))
	if open > 1 {
		parts = append(parts, fmt.Sprintf("+%d more open", open-1))
	}
	return strings.Join(parts, " · ")
}

// itemLine is a task's first line: id, priority, title, assignee, age, Linear key.
func itemLine(it DigestItem, now time.Time) string {
	b := it.Task
	parts := []string{fmt.Sprintf("**%s** P%d %s", b.ID, b.Priority, shortTitle(b.Title, 90))}
	if b.Assignee != "" {
		parts = append(parts, "@"+b.Assignee)
	}
	age := "updated " + ago(b.UpdatedAt, now)
	if it.Stale {
		age = "STALE since " + ago(b.UpdatedAt, now)
	}
	parts = append(parts, age)
	if it.Parked && it.ParkedReason != "" {
		parts = append(parts, it.ParkedReason)
	}
	if !it.ExpiresAt.IsZero() {
		parts = append(parts, expiryWords(it.ExpiresAt, now))
	}
	if it.Linear != "" {
		parts = append(parts, it.Linear)
	}
	return strings.Join(parts, " · ")
}

// itemDetail is the second line: why the task is where it is.
func itemDetail(it DigestItem) string {
	b := it.Task
	var parts []string
	switch it.State.Kind {
	case ThreadWaiting:
		switch it.State.Waiting {
		case WaitPrompt:
			parts = append(parts, "agent stopped at a prompt")
		case WaitCommand:
			parts = append(parts, "RUN: "+shortTitle(it.State.Command, 200))
		default:
			parts = append(parts, needsMeSummaryNote(b.Notes, 240))
		}
	case ThreadBlocked:
		if len(it.Blockers) > 0 {
			parts = append(parts, "blocked by "+strings.Join(it.Blockers, ", "))
		}
		if b.Status == StatusBlocked {
			parts = append(parts, lastNote(b.Notes, 200))
		}
	case ThreadWorking, ThreadIdle, ThreadNoAgent, ThreadMerged:
		if it.Agent != "" {
			parts = append(parts, "agent "+it.Agent)
		} else {
			parts = append(parts, "no agent")
		}
		if it.State.RollingOut {
			parts = append(parts, "rolling out")
		}
	}
	if it.PR != nil {
		parts = append(parts, prLine(it.PR, it.OpenPRs))
	}
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

func (d Digest) count(s Section) int { return len(d.Sections[s]) }

func (d Digest) needsYouSplit() (active, parked []DigestItem, snoozed, dormant int) {
	for _, it := range d.Sections[SecNeedsYou] {
		if it.Parked {
			parked = append(parked, it)
			if it.parkedKind == parkedReasonSnoozed {
				snoozed++
			} else {
				dormant++
			}
		} else {
			active = append(active, it)
		}
	}
	return active, parked, snoozed, dormant
}

func (d Digest) stale() int {
	n := 0
	for _, items := range d.Sections {
		for _, it := range items {
			if it.Stale {
				n++
			}
		}
	}
	return n
}

type digestSummaryJSON struct {
	Total          int    `json:"total"`
	Stale          int    `json:"stale"`
	NeedsYou       int    `json:"needs_you"`
	NeedsYouActive int    `json:"needs_you_active"`
	NeedsYouParked int    `json:"needs_you_parked"`
	Waiting        int    `json:"waiting"`
	Merged         int    `json:"merged"`
	RollingOut     int    `json:"rolling_out"`
	Blocked        int    `json:"blocked"`
	InProgress     int    `json:"in_progress"`
	Ready          int    `json:"ready"`
	Backlog        int    `json:"backlog"`
	Expiring       int    `json:"expiring"`
	Expired        int    `json:"expired"`
	Headline       string `json:"headline"`
	Quiet          string `json:"quiet"`
}

type digestItemJSON struct {
	Task         string     `json:"bead"` // compat: phase B (#434)
	Title        string     `json:"title"`
	Status       string     `json:"status"`
	Priority     int        `json:"priority"`
	Assignee     string     `json:"assignee,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at,omitzero"`
	Agent        string     `json:"agent,omitempty"`
	Linear       string     `json:"linear,omitempty"`
	Stale        bool       `json:"stale,omitempty"`
	Parked       bool       `json:"parked,omitempty"`
	ParkedReason string     `json:"parked_reason,omitempty"`
	SnoozedUntil *time.Time `json:"snoozed_until,omitempty"`
	Detail       string     `json:"detail,omitempty"`
	Blockers     []string   `json:"blockers,omitempty"`
	PR           *DigestPR  `json:"pr"`
	OpenPRs      int        `json:"open_prs,omitempty"`
	OutboxDelta  string     `json:"outbox_delta,omitempty"`
	DayCount     int        `json:"day_count,omitempty"`
	StillWaiting string     `json:"still_waiting,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// digestExpiredJSON is a task that expired since the last digest.
type digestExpiredJSON struct {
	Task     string    `json:"task"`
	Title    string    `json:"title"`
	Priority int       `json:"priority"`
	ClosedAt time.Time `json:"closed_at"`
	Reason   string    `json:"reason"`
}

type digestJSON struct {
	At                 time.Time         `json:"at"`
	Summary            digestSummaryJSON `json:"summary"`
	Warnings           []string          `json:"warnings,omitempty"`
	Backups            string            `json:"backups,omitempty"`
	Changes            []string          `json:"changes"`
	HeldChanges        []string          `json:"held_changes,omitempty"`
	PreSurfaceResolved []PreSurfaceNote  `json:"presurface_resolved,omitempty"`
	NeedsYou           []digestItemJSON  `json:"needs_you"`
	NeedsYouParked     []digestItemJSON  `json:"needs_you_parked"`
	Waiting            []digestItemJSON  `json:"waiting"`
	Merged             []digestItemJSON  `json:"merged"`
	RollingOut         []digestItemJSON  `json:"rolling_out"`
	Blocked            []digestItemJSON  `json:"blocked"`
	InProgress         []digestItemJSON  `json:"in_progress"`
	Ready              []digestItemJSON  `json:"ready"`
	Backlog            []digestItemJSON  `json:"backlog"`
	// Expiring is every task on notice, soonest first; Expired every task
	// that expired since the last digest. The text folds each into a line.
	Expiring []digestItemJSON    `json:"expiring"`
	Expired  []digestExpiredJSON `json:"expired"`
}

// renderDigestJSON encodes the digest sections as JSON, keyed by section name.
func renderDigestJSON(d Digest) ([]byte, error) {
	encodeItems := func(src []DigestItem) []digestItemJSON {
		out := make([]digestItemJSON, 0, len(src))
		for _, it := range src {
			var snoozed, expires *time.Time
			if !it.SnoozedUntil.IsZero() {
				u := it.SnoozedUntil
				snoozed = &u
			}
			if !it.ExpiresAt.IsZero() {
				u := it.ExpiresAt
				expires = &u
			}
			out = append(out, digestItemJSON{
				Task:         it.Task.ID,
				Title:        it.Task.Title,
				Status:       it.Task.Status,
				Priority:     it.Task.Priority,
				Assignee:     it.Task.Assignee,
				UpdatedAt:    it.Task.UpdatedAt,
				Agent:        it.Agent,
				Linear:       it.Linear,
				Stale:        it.Stale,
				Parked:       it.Parked,
				ParkedReason: it.ParkedReason,
				SnoozedUntil: snoozed,
				Detail:       itemDetail(it),
				Blockers:     it.Blockers,
				PR:           it.PR,
				OpenPRs:      it.OpenPRs,
				OutboxDelta:  it.OutboxDelta,
				DayCount:     it.DayCount,
				StillWaiting: it.StillWaiting,
				ExpiresAt:    expires,
			})
		}
		return out
	}
	items := func(sec Section) []digestItemJSON {
		return encodeItems(d.Sections[sec])
	}
	activeNeeds, parkedNeeds, _, _ := d.needsYouSplit()
	changes := d.Changes()
	if changes == nil {
		changes = []string{}
	}
	doc := digestJSON{
		At: d.At,
		Summary: digestSummaryJSON{
			Total:          d.Total,
			Stale:          d.stale(),
			NeedsYou:       d.count(SecNeedsYou),
			NeedsYouActive: len(activeNeeds),
			NeedsYouParked: len(parkedNeeds),
			Waiting:        d.count(SecWaiting),
			Merged:         d.count(SecMerged),
			RollingOut:     d.count(SecRollingOut),
			Blocked:        d.count(SecBlocked),
			InProgress:     d.count(SecInProgress),
			Ready:          d.count(SecReady),
			Backlog:        d.count(SecBacklog),
			Expiring:       len(d.Expiring),
			Expired:        len(d.Expired),
			Headline:       d.headline(),
			Quiet:          d.quiet(),
		},
		Warnings:           d.Warnings,
		Backups:            d.Backups,
		Changes:            changes,
		HeldChanges:        d.HeldChanges,
		PreSurfaceResolved: d.PreSurfaceResolved,
		NeedsYou:           encodeItems(activeNeeds),
		NeedsYouParked:     encodeItems(parkedNeeds),
		Waiting:            items(SecWaiting),
		Merged:             items(SecMerged),
		RollingOut:         items(SecRollingOut),
		Blocked:            items(SecBlocked),
		InProgress:         items(SecInProgress),
		Ready:              items(SecReady),
		Backlog:            items(SecBacklog),
		Expiring:           encodeItems(d.Expiring),
		Expired:            []digestExpiredJSON{},
	}
	for _, b := range d.Expired {
		doc.Expired = append(doc.Expired, digestExpiredJSON{Task: b.ID, Title: b.Title, Priority: b.Priority, ClosedAt: b.ClosedAt, Reason: strings.TrimSpace(b.CloseReason)})
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// DigestPRs looks up each PR's state, review decision and check rollup, keyed
// by URL, in one GraphQL query per digestBatch PRs, the queries in parallel.
// It also returns how many queries it made.
func (g GH) DigestPRs(urls []string) (map[string]DigestPR, int, error) {
	chunks := slices.Collect(slices.Chunk(urls, digestBatch))
	outs := make([][]byte, len(chunks))
	errs := make([]error, len(chunks))
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Go(func() {
			q, _ := digestQuery(chunk)
			outs[i], errs[i] = g.graphql(q)
		})
	}
	wg.Wait()
	prs := map[string]DigestPR{}
	for i, chunk := range chunks {
		if errs[i] != nil {
			return prs, len(chunks), errs[i]
		}
		_, alias := digestQuery(chunk)
		if err := parseDigestPRs(outs[i], alias, prs); err != nil {
			return prs, len(chunks), err
		}
	}
	return prs, len(chunks), nil
}

// digestBatch is smaller than lookupBatch: GitHub answers a query in time
// roughly proportional to its PRs' check rollups, so smaller queries in
// parallel finish sooner for the same rate-limit points.
const digestBatch = 20

const digestPRFields = "number url state isDraft reviewDecision mergeable mergedAt headRefOid mergeStateStatus commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }"

func digestQuery(urls []string) (string, map[string]string) {
	var q strings.Builder
	alias := map[string]string{}
	for i, u := range urls {
		m := prURL.FindStringSubmatch(u)
		if m == nil {
			continue
		}
		owner, name, _ := strings.Cut(m[1], "/")
		a := fmt.Sprintf("p%d", i)
		alias[a] = u
		fmt.Fprintf(&q, "%s: repository(owner: %q, name: %q) { pullRequest(number: %s) { %s } } ", a, owner, name, m[2], digestPRFields)
	}
	return "{ " + q.String() + "}", alias
}

func parseDigestPRs(out []byte, alias map[string]string, prs map[string]DigestPR) error {
	type node struct {
		DigestPR
		Commits struct {
			Nodes []struct {
				Commit struct {
					Rollup *struct {
						State string `json:"state"`
					} `json:"statusCheckRollup"`
				} `json:"commit"`
			} `json:"nodes"`
		} `json:"commits"`
	}
	var resp struct {
		Data map[string]*struct {
			PullRequest *node `json:"pullRequest"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return err
	}
	for a, u := range alias {
		r := resp.Data[a]
		if r == nil || r.PullRequest == nil {
			continue
		}
		pr := r.PullRequest.DigestPR
		if n := r.PullRequest.Commits.Nodes; len(n) > 0 && n[0].Commit.Rollup != nil {
			pr.Checks = n[0].Commit.Rollup.State
		}
		prs[u] = pr
	}
	return nil
}
