package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

type TickerState struct {
	Threads           map[string]Snapshot   `json:"threads"`
	LastTick          time.Time             `json:"last_tick"`
	LastGH            time.Time             `json:"last_gh"`
	LastGHAttempt     time.Time             `json:"last_gh_attempt,omitempty"`
	LastLinear        time.Time             `json:"last_linear,omitempty"`
	LastLinearAttempt time.Time             `json:"last_linear_attempt,omitempty"`
	PRs               map[string]PR         `json:"prs"`                   // by task id, from the last gh pass
	MergedPRs         map[string][]PR       `json:"merged_prs,omitempty"`  // each task's merged PRs, from the last gh pass
	Runs              map[string][]Run      `json:"runs"`                  // by task id, from the last gh pass
	RunBackoff        map[string]RunBackoff `json:"run_backoff,omitempty"` // backoff for erroring noted runs without a prior snapshot
	Noted             map[string]PR         `json:"noted_prs,omitempty"`   // by URL: linked PRs outside the listings, from the last gh pass
	LastNudge         time.Time             `json:"last_nudge"`
	Login             string                `json:"login"`
	CoordReady        time.Time             `json:"coord_ready"`
	CoordSeq          int64                 `json:"coord_seq"`
	// Layer2Revive is when the ticker last tried to revive a Claude Code
	// Layer 2 (coordinator_claude.go).
	Layer2Revive time.Time `json:"layer2_revive,omitzero"`
	// Layer2ReviveFailures counts failed revives in a row; each doubles the
	// wait before the next.
	Layer2ReviveFailures int                   `json:"layer2_revive_failures,omitempty"`
	GHFailingFor         time.Time             `json:"gh_failing_since"`
	GHFailingIn          []string              `json:"gh_failing_in"` // repos whose PR listing failed
	LastVerify           time.Time             `json:"last_verify"`
	Verified             map[string]VerifyMark `json:"verified,omitempty"`     // legacy; persisted in verify-state.json
	VerifyRepos          map[string]VerifyRepo `json:"verify_repos,omitempty"` // legacy; persisted in verify-state.json
	LastOrphanFinish     time.Time             `json:"last_orphan_finish,omitempty"`
	// PaneReaps holds finished panes waiting out the reaper's grace
	// period (panereap.go), by task id.
	PaneReaps map[string]paneReapMark `json:"pane_reaps,omitempty"`
	Orphans   map[string]OrphanMark   `json:"orphans,omitempty"`
	Blockers  BlockerState            `json:"blockers,omitempty"`
	GHLeft    int                     `json:"gh_left"`    // GraphQL points left, as of GHLeftAt
	GHLeftAt  time.Time               `json:"gh_left_at"` // when a verify pass last read GHLeft
	// Intervals are the running ticker's, which a config edit since it
	// started doesn't change: status measures lateness against these.
	Intervals *Intervals `json:"intervals,omitempty"`
	// Desk tracks the delegated desk session's wakeups (pidesk.go); nil
	// in direct mode.
	Desk *DeskWakeState `json:"desk,omitempty"`
	// Exec tracks the delegated background coordinator, quartermaster-exec:
	// its inbox wakeups and outages (execliveness.go). nil unless delegated
	// mode runs it on pi-rpc.
	Exec *ExecWakeState `json:"exec,omitempty"`
}

type Intervals struct {
	Tick   time.Duration `json:"tick"`
	GH     time.Duration `json:"gh"`
	Verify time.Duration `json:"verify"`
}

func intervalsOf(cfg Config) Intervals {
	gh := cfg.ghEvery()
	if !cfg.ghPollingEnabled() {
		gh = 0
	}
	return Intervals{Tick: cfg.tick(), GH: gh, Verify: cfg.verifyEvery()}
}

func statePath() string       { return filepath.Join(stateDir(), "state.json") }
func verifyStatePath() string { return filepath.Join(stateDir(), "verify-state.json") }
func heartbeatPath() string   { return filepath.Join(stateDir(), "ticker-heartbeat.json") }

type verifyState struct {
	Verified    map[string]VerifyMark `json:"verified,omitempty"`
	VerifyRepos map[string]VerifyRepo `json:"verify_repos,omitempty"`
}

type tickerHeartbeat struct {
	LastTick  time.Time  `json:"last_tick"`
	Intervals *Intervals `json:"intervals,omitempty"`
}

func loadTickerHeartbeat() (tickerHeartbeat, bool) {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		hb, found, herr := rt.ops.LoadTickerHeartbeat(context.Background())
		if herr != nil || !found || hb.LastTick.IsZero() {
			return tickerHeartbeat{}, false
		}
		out, cerr := storeConvert[tickerHeartbeat](hb)
		if cerr != nil || out.LastTick.IsZero() {
			return tickerHeartbeat{}, false
		}
		return out, true
	} else if err != nil {
		return tickerHeartbeat{}, false
	}
	var hb tickerHeartbeat
	b, err := os.ReadFile(heartbeatPath())
	if err != nil || json.Unmarshal(b, &hb) != nil || hb.LastTick.IsZero() {
		return tickerHeartbeat{}, false
	}
	return hb, true
}

func saveTickerHeartbeat(lastTick time.Time, iv *Intervals) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		hb, cerr := storeConvert[store.TickerHeartbeat](tickerHeartbeat{LastTick: lastTick, Intervals: iv})
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveTickerHeartbeat(context.Background(), hb)
	}
	b, err := json.Marshal(tickerHeartbeat{LastTick: lastTick, Intervals: iv})
	if err != nil {
		return err
	}
	return writeAtomic(heartbeatPath(), b)
}

// loadVerifyStateInto populates st.Verified and st.VerifyRepos from
// verify-state.json when present, leaving any legacy state.json verify data
// intact when verify-state.json has not been migrated yet.
func loadVerifyStateInto(st *TickerState) {
	if st == nil {
		return
	}
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		vs, verr := rt.verify.Load(context.Background())
		if verr != nil {
			return
		}
		conv, cerr := storeConvert[verifyState](vs)
		if cerr == nil {
			st.Verified = conv.Verified
			st.VerifyRepos = conv.VerifyRepos
		}
		return
	} else if err != nil {
		return
	}
	b, err := os.ReadFile(verifyStatePath())
	if err != nil {
		return
	}
	var vs verifyState
	if json.Unmarshal(b, &vs) == nil {
		st.Verified = vs.Verified
		st.VerifyRepos = vs.VerifyRepos
	}
}

func saveVerifyState(s TickerState) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		vs, cerr := storeConvert[store.VerifyState](verifyState{
			Verified:    s.Verified,
			VerifyRepos: s.VerifyRepos,
		})
		if cerr != nil {
			return cerr
		}
		return rt.verify.Save(context.Background(), vs)
	}
	b, err := json.Marshal(verifyState{
		Verified:    s.Verified,
		VerifyRepos: s.VerifyRepos,
	})
	if err != nil {
		return err
	}
	return writeAtomic(verifyStatePath(), b)
}

func loadState() TickerState {
	s := TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		st, lerr := rt.ops.LoadTickerState(context.Background())
		if lerr == nil {
			if conv, cerr := storeConvert[TickerState](st); cerr == nil {
				s = conv
			}
		}
		if s.Threads == nil {
			s.Threads = map[string]Snapshot{}
		}
		if s.PRs == nil {
			s.PRs = map[string]PR{}
		}
		return s
	} else if err != nil {
		return s
	}
	b, err := os.ReadFile(statePath())
	if err == nil {
		_ = json.Unmarshal(b, &s)
	}
	if hb, ok := loadTickerHeartbeat(); ok && hb.LastTick.After(s.LastTick) {
		s.LastTick = hb.LastTick
		if hb.Intervals != nil {
			s.Intervals = hb.Intervals
		}
	}
	if s.Threads == nil {
		s.Threads = map[string]Snapshot{}
	}
	if s.PRs == nil {
		s.PRs = map[string]PR{}
	}
	return s
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func coreStateBytes(s TickerState) ([]byte, error) {
	core := s
	core.LastTick = time.Time{}
	core.Verified = nil
	core.VerifyRepos = nil
	return json.Marshal(core)
}

func saveCoreState(s TickerState) error {
	core := s
	core.Verified = nil
	core.VerifyRepos = nil
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		st, cerr := storeConvert[store.TickerState](core)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveTickerState(context.Background(), st)
	}
	b, err := json.Marshal(core)
	if err != nil {
		return err
	}
	if err := writeAtomic(statePath(), b); err != nil {
		return err
	}
	if err := os.Remove(heartbeatPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func saveState(s TickerState) error {
	if len(s.Verified) > 0 || len(s.VerifyRepos) > 0 {
		if err := saveVerifyState(s); err != nil {
			return err
		}
	}
	return saveCoreState(s)
}

// tickerStateStore tracks the last persisted state.json snapshot so unchanged
// ticks skip rewriting state.json and persist only the small heartbeat file.
type tickerStateStore struct {
	loaded       bool
	hasLegacyVer bool
	diskMtimeNS  int64
	diskSize     int64
	lastCore     []byte
	lastTick     time.Time
	lastState    TickerState
}

func (s *tickerStateStore) invalidate() {
	s.loaded = false
}

func (s *tickerStateStore) load() TickerState {
	if pg, err := runtimeStoreIsPostgres(); err != nil {
		return TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}
	} else if pg {
		st := loadState()
		s.hasLegacyVer = len(st.Verified) > 0 || len(st.VerifyRepos) > 0
		s.lastCore, _ = coreStateBytes(st)
		s.lastTick = st.LastTick
		s.lastState = st
		s.diskSize = 1
		s.loaded = true
		return st
	}
	fi, err := os.Stat(statePath())
	if s.loaded && err == nil && fi.ModTime().UnixNano() == s.diskMtimeNS && fi.Size() == s.diskSize {
		return s.lastState
	}
	st := loadState()
	s.hasLegacyVer = len(st.Verified) > 0 || len(st.VerifyRepos) > 0
	s.lastCore, _ = coreStateBytes(st)
	s.lastTick = st.LastTick
	s.lastState = st
	if err == nil {
		s.diskMtimeNS = fi.ModTime().UnixNano()
		s.diskSize = fi.Size()
		s.loaded = true
	} else {
		s.diskMtimeNS = 0
		s.diskSize = -1
		s.loaded = false
	}
	return st
}

func (s *tickerStateStore) save(st TickerState) (wroteState bool, err error) {
	curCore, err := coreStateBytes(st)
	if err != nil {
		return false, err
	}
	needFull := s.diskSize < 0 || s.hasLegacyVer || !bytes.Equal(curCore, s.lastCore)
	if needFull {
		if err := saveState(st); err != nil {
			return false, err
		}
		st.Verified = nil
		st.VerifyRepos = nil
		s.hasLegacyVer = false
		s.lastCore = curCore
		s.lastTick = st.LastTick
		s.lastState = st
		if pg, pgErr := runtimeStoreIsPostgres(); pgErr != nil {
			s.loaded = false
		} else if pg {
			s.diskSize = 1
			s.loaded = true
		} else if fi, statErr := os.Stat(statePath()); statErr == nil {
			s.diskMtimeNS = fi.ModTime().UnixNano()
			s.diskSize = fi.Size()
			s.loaded = true
		} else {
			s.loaded = false
		}
		return true, nil
	}
	if !st.LastTick.Equal(s.lastTick) {
		if err := saveTickerHeartbeat(st.LastTick, st.Intervals); err != nil {
			return false, err
		}
		s.lastTick = st.LastTick
		s.lastState = st
	}
	return false, nil
}

type Ticker struct {
	cfg             Config
	herdr           Herdr
	tasks           Tasks
	gh              GH
	log             *log.Logger
	side            *sidebar
	watchEnv        *WatchEnv
	jobEnv          *JobEnv
	scheduleEnv     *ScheduleEnv
	scheduleGate    *scheduleTickerGate
	orphanEnv       *orphanFinishEnv
	blockerEnv      *blockerWakeEnv
	ciRerunEnv      *ciRerunEnv
	notifyEnv       *notifyEnv
	notifyCtx       context.Context
	notifyWG        *sync.WaitGroup
	execEnv         *coordinatorExecWatchEnv
	linearPoll      func([]string) (map[string]linearIssue, error)
	paneReapClose   func(host, pane string) error
	paneReapObserve func() ([]Agent, bool, error)
	paneReapEnv     *paneReapEnv
	reapGate        *paneReapGate
	now             func() time.Time
}

func (t Ticker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func newTicker(cfg Config, logger *log.Logger) Ticker {
	h := newHerdr().on(cfg.coordSocket())
	return Ticker{cfg: cfg, herdr: h, tasks: Tasks{}, gh: GH{repo: cfg.Repo}, log: logger, side: newSidebar(h, cfg.tick(), logger), scheduleGate: &scheduleTickerGate{}, reapGate: &paneReapGate{}}
}

// gather joins tasks, agents and PRs into threads. Only tasks a worker could
// be on (in_progress, needs_me, blocked) are threads, while open child tasks
// are still counted so parent tasks with open children are not classified as
// merged.
func (t Ticker) gather(st *TickerState, now time.Time) ([]Thread, map[string]Agent, error) {
	threads, _, agents, _, _, _, _, err := t.gatherAll(st, now)
	return threads, agents, err
}

func (t Ticker) gatherAll(st *TickerState, now time.Time) ([]Thread, []Task, map[string]Agent, bool, map[string]PR, map[string]PR, bool, error) {
	all, err := t.tasks.NonClosed()
	if err != nil {
		return nil, nil, nil, false, nil, nil, false, err
	}
	children := openChildCounts(all)
	var active []Task
	for _, b := range all {
		if isActiveStatus(b.Status) {
			active = append(active, b)
		}
	}
	agents, agentsComplete, err := t.herdr.observedAgents()
	if err != nil {
		// Task truth is available even if worker transport is not. Return
		// those observations for desktop alerts only; do not run ordinary
		// transitions against missing agents or treat them as gone.
		threads := make([]Thread, len(active))
		for i, b := range active {
			threads[i] = Thread{Task: b, OpenChildren: children[b.ID]}
		}
		return threads, all, nil, false, nil, nil, false, err
	}
	byName := map[string]Agent{}
	for _, a := range agents {
		if a.Name != "" {
			byName[a.Name] = a
		}
	}
	var freshPRs, knownPRs map[string]PR
	ghRefreshed := false
	every := t.cfg.ghEvery()
	if !t.cfg.forgeEnabled() || every <= 0 {
		st.GHFailingIn = nil
		st.GHFailingFor = time.Time{}
		_ = clearSourceHealth(SourceGitHub)
	} else {
		lastGHPoll := st.LastGH
		if st.LastGHAttempt.After(lastGHPoll) {
			lastGHPoll = st.LastGHAttempt
		}
		if now.Sub(lastGHPoll) >= every {
			ghRepos := t.cfg.githubRepos()
			if len(ghRepos) == 0 {
				st.GHFailingIn = nil
				st.GHFailingFor = time.Time{}
				_ = clearSourceHealth(SourceGitHub)
			} else {
				ghSet := make(map[string]bool, len(ghRepos))
				for _, r := range ghRepos {
					ghSet[r] = true
				}
				var ghActive []Task
				for _, b := range active {
					if ghSet[filepath.Clean(t.cfg.repoFor(b))] {
						ghActive = append(ghActive, b)
					}
				}
				st.LastGHAttempt = now
				var ghErr error
				freshPRs, knownPRs, ghErr = t.refreshPRsForChecked(st, ghActive, ghRepos)
				t.refreshRunsFor(st, ghActive, all)
				if ghErr != nil {
					// Freeze st.LastGH on poll error so the watermark never
					// advances past an unverified window.
					if err := recordSourceError(SourceGitHub, ghErr, now, true); err != nil && t.log != nil {
						t.log.Printf("source health (github): %v", err)
					}
				} else {
					st.LastGH = now
					ghRefreshed = true
					if err := recordSourceOK(SourceGitHub, now); err != nil && t.log != nil {
						t.log.Printf("source health (github): %v", err)
					}
				}
			}
		}
	}
	threads := make([]Thread, 0, len(active))
	for _, b := range active {
		th := threadForAtRaw(t.cfg, *st, b, byName, now)
		th.OpenChildren = children[b.ID]
		th.AgentUnknown = !agentsComplete && th.Agent == nil
		threads = append(threads, th.derive())
	}
	return threads, all, byName, agentsComplete, freshPRs, knownPRs, ghRefreshed, nil
}

// threadFor joins one task with its agent, by name, and what the last gh pass
// knows of its PRs and runs.
func threadFor(cfg Config, st TickerState, b Task, byName map[string]Agent) Thread {
	return threadForAt(cfg, st, b, byName, time.Now())
}

func threadForAt(cfg Config, st TickerState, b Task, byName map[string]Agent, now time.Time) Thread {
	return threadForAtRaw(cfg, st, b, byName, now).derive()
}

func threadForAtRaw(cfg Config, st TickerState, b Task, byName map[string]Agent, now time.Time) Thread {
	th := Thread{Task: b, Linear: cfg.linearKey(b)}
	th.Profile, _ = cfg.taskProfile(b)
	if a, ok := byName[agentName(b.ID)]; ok {
		th.Agent = &a
	}
	if cfg.forgeEnabled() {
		// PRs already holds the canonical selection with detailed evidence. Do
		// not promote a light Noted lookup after a failed detail fetch: it would
		// establish a false zero-review baseline for the next successful pass.
		if pr, ok := st.PRs[b.ID]; ok {
			// The ticker reloads its state every tick. Preserve a successful
			// observation between polls, but never indefinitely (or after a
			// failed refresh, which clears the gate in gatePRs).
			if pr.Gate != nil {
				age := now.Sub(pr.Gate.At)
				if every := cfg.ghEvery(); every <= 0 || age < 0 || age > 2*every {
					pr.Gate, pr.DetailsFresh = nil, false
				}
			}
			policy := tickerMergePolicy(cfg, b, pr)
			pr.Policy = &policy
			th.PR = &pr
			th.Checks = summarizeChecksWith(pr.Checks, cfg.IgnoreChecks)
			th.Reviews = reviewsNotBy(pr.Reviews, st.Login)
			th.BotReviews = botReviews(pr.Reviews)
		}
		th.Merged = st.MergedPRs[b.ID]
		th.Runs = st.Runs[b.ID]
	}
	return restoreThreadEvidence(th, st.Threads[b.ID])
}

func (t Ticker) refreshPRs(st *TickerState, active []Task) (map[string]PR, map[string]PR) {
	if !t.cfg.forgeEnabled() {
		st.GHFailingIn = nil
		st.GHFailingFor = time.Time{}
		return nil, nil
	}
	ghRepos := t.cfg.githubRepos()
	if len(ghRepos) == 0 {
		st.GHFailingIn = nil
		st.GHFailingFor = time.Time{}
		return nil, nil
	}
	ghSet := make(map[string]bool, len(ghRepos))
	for _, r := range ghRepos {
		ghSet[r] = true
	}
	var ghActive []Task
	for _, b := range active {
		if ghSet[filepath.Clean(t.cfg.repoFor(b))] {
			ghActive = append(ghActive, b)
		}
	}
	return t.refreshPRsFor(st, ghActive, ghRepos)
}

func (t Ticker) refreshPRsFor(st *TickerState, active []Task, ghRepos []string) (map[string]PR, map[string]PR) {
	fresh, known, _ := t.refreshPRsForChecked(st, active, ghRepos)
	return fresh, known
}

func (t Ticker) refreshPRsForChecked(st *TickerState, active []Task, ghRepos []string) (map[string]PR, map[string]PR, error) {
	if len(ghRepos) == 0 {
		st.GHFailingIn = nil
		st.GHFailingFor = time.Time{}
		return nil, nil, nil
	}
	if st.Login == "" {
		st.Login = t.gh.Login()
	}
	var pollErrs []error
	mine, failingIn, mineErrs := t.mineReposWithErr(ghRepos)
	st.GHFailingIn = failingIn
	if len(st.GHFailingIn) == 0 {
		st.GHFailingFor = time.Time{}
	} else if st.GHFailingFor.IsZero() {
		st.GHFailingFor = t.clock()
	}
	for _, repo := range failingIn {
		if err := mineErrs[repo]; err != nil {
			pollErrs = append(pollErrs, fmt.Errorf("gh %s: %w", repo, err))
		} else {
			pollErrs = append(pollErrs, fmt.Errorf("gh %s: PR listing failed", repo))
		}
	}
	inList := map[string]PR{}
	for _, list := range mine {
		for _, pr := range list {
			inList[pr.URL] = pr
		}
	}
	noted, notedErr := t.notedPRsWithErr(st, active, mine, inList)
	if notedErr != nil {
		pollErrs = append(pollErrs, fmt.Errorf("gh linked PRs: %w", notedErr))
	}
	owner := prOwner(t.cfg, active, mine)
	found := make([]*PR, len(active))
	merged := make([][]PR, len(active))
	if hc := t.gh.httpClient(); hc != nil {
		type selection struct {
			pr         PR
			ok         bool
			listed     bool
			needDetail bool
		}
		sels := make([]selection, len(active))
		var openURLs []string
		seenURL := map[string]bool{}
		for i, b := range active {
			own, listed := repoPRs(t.cfg, b, mine)
			if !listed {
				old, ok := st.PRs[b.ID]
				old.Gate, old.DetailsFresh = nil, false // cached details are not merge evidence
				if ok {
					found[i] = &old
				}
				merged[i] = st.MergedPRs[b.ID]
				continue
			}
			byURL := map[string]PR{}
			for _, u := range NotedPRs(b.Notes) {
				if pr, ok := inList[u]; ok {
					byURL[u] = pr
				} else if pr, ok := noted[u]; ok {
					byURL[u] = pr
				}
			}
			pr, m, ok := prForTask(b, t.cfg.BranchPrefix, own, byURL, owner)
			merged[i] = m
			sels[i] = selection{pr: pr, ok: ok, listed: true, needDetail: ok && pr.State == "OPEN"}
			if sels[i].needDetail && !seenURL[pr.URL] {
				seenURL[pr.URL] = true
				openURLs = append(openURLs, pr.URL)
			} else if ok && !sels[i].needDetail {
				found[i] = &pr
			}
		}
		var details map[string]PR
		var detailErrs map[string]error
		if len(openURLs) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*ghHTTPTimeout)
			details, detailErrs = hc.ViewDetails(ctx, openURLs)
			cancel()
		}
		for i, b := range active {
			if !sels[i].needDetail {
				continue
			}
			pr := sels[i].pr
			full, ok := details[pr.URL]
			err := detailErrs[pr.URL]
			if ok && err == nil && !full.botReviewsResolved {
				err = t.gh.MarkBotReviews(&full)
			}
			if ok && err == nil {
				full.DetailsFresh = true
				found[i] = &full
				continue
			}
			if err == nil {
				err = fmt.Errorf("missing PR detail")
			}
			pollErrs = append(pollErrs, fmt.Errorf("gh pr view %d: %w", pr.Number, err))
			t.log.Printf("gh pr view %d: %v", pr.Number, err)
			old, hasOld := st.PRs[b.ID]
			if !hasOld || old.Number != pr.Number {
				continue
			}
			old.Gate, old.DetailsFresh = nil, false
			found[i] = &old
		}
	} else {
		// CLI fallback: each task costs a gh pr view or two; run them a few at a
		// time so a pass over dozens of tasks doesn't take a minute.
		detailErrs := make([]error, len(active))
		eachLimit(len(active), ghParallel, func(i int) {
			pr, m, ok, derr := t.taskPRWithErr(st, active[i], mine, inList, noted, owner)
			if ok {
				found[i] = &pr
			}
			merged[i] = m
			detailErrs[i] = derr
		})
		for _, derr := range detailErrs {
			if derr != nil {
				pollErrs = append(pollErrs, derr)
			}
		}
	}
	prs := map[string]PR{}
	st.MergedPRs = map[string][]PR{}
	for i, b := range active {
		if found[i] != nil {
			prs[b.ID] = *found[i]
		}
		if len(merged[i]) > 0 {
			st.MergedPRs[b.ID] = merged[i]
		}
	}
	if gateErr := t.gatePRsWithErr(prs); gateErr != nil {
		pollErrs = append(pollErrs, fmt.Errorf("gh merge gates: %w", gateErr))
	}
	st.PRs = prs
	fresh := map[string]PR{}
	mergePRMap(fresh, inList)
	mergePRMap(fresh, noted)
	known := map[string]PR{}
	mergePRMap(known, fresh)
	for _, list := range st.MergedPRs {
		for _, p := range list {
			if p.URL != "" {
				mergePRMap(known, map[string]PR{p.URL: p})
			}
		}
	}
	for _, p := range st.PRs {
		if p.URL != "" {
			mergePRMap(known, map[string]PR{p.URL: p})
		}
	}
	if len(pollErrs) == 0 {
		return fresh, known, nil
	}
	parts := make([]string, 0, len(pollErrs))
	for _, err := range pollErrs {
		parts = append(parts, err.Error())
	}
	return fresh, known, errors.New(strings.Join(parts, "; "))
}

// mineRepos fetches each repository's authored PRs with bounded concurrency.
// When direct HTTP/2 transport is active, repositories are batched into small
// GraphQL queries run concurrently over a pooled HTTP/2 connection; otherwise
// it runs bounded-parallel `gh pr list` subprocesses. Failure ordering matches
// ghRepos deterministically.
func (t Ticker) mineRepos(ghRepos []string) (map[string][]PR, []string) {
	mine, failingIn, _ := t.mineReposWithErr(ghRepos)
	return mine, failingIn
}

func (t Ticker) mineReposWithErr(ghRepos []string) (map[string][]PR, []string, map[string]error) {
	mine := make(map[string][]PR, len(ghRepos))
	var failingIn []string
	failingErrs := map[string]error{}
	if len(ghRepos) == 0 {
		return mine, nil, nil
	}

	if hc := t.gh.httpClient(); hc != nil {
		refs := make([]ghRepoRef, len(ghRepos))
		resolveErrs := make([]error, len(ghRepos))
		eachLimit(len(ghRepos), ghParallel, func(i int) {
			refs[i], resolveErrs[i] = hc.resolveRepo(ghRepos[i])
		})
		resolved := make(map[string]ghRepoRef, len(ghRepos))
		var unresolved []int
		for i, repo := range ghRepos {
			if resolveErrs[i] == nil {
				resolved[repo] = refs[i]
			} else {
				unresolved = append(unresolved, i)
			}
		}
		var got map[string][]PR
		var errs map[string]error
		if len(resolved) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 2*ghHTTPTimeout)
			got, errs = hc.MineBatch(ctx, resolved)
			cancel()
		}
		fbPRs := make([][]PR, len(unresolved))
		fbErrs := make([]error, len(unresolved))
		if len(unresolved) > 0 {
			if t.gh.http != nil {
				for j, idx := range unresolved {
					fbErrs[j] = resolveErrs[idx]
				}
			} else {
				eachLimit(len(unresolved), ghParallel, func(j int) {
					fbPRs[j], fbErrs[j] = GH{repo: ghRepos[unresolved[j]]}.Mine()
				})
			}
		}
		fbIdx := make(map[int]int, len(unresolved))
		for j, idx := range unresolved {
			fbIdx[idx] = j
		}
		for i, repo := range ghRepos {
			if j, isFB := fbIdx[i]; isFB {
				if fbErrs[j] != nil {
					t.log.Printf("gh %s: %v", repo, fbErrs[j])
					failingIn = append(failingIn, repo)
					failingErrs[repo] = fbErrs[j]
					continue
				}
				mine[repo] = fbPRs[j]
				continue
			}
			if err := errs[repo]; err != nil {
				t.log.Printf("gh %s: %v", repo, err)
				failingIn = append(failingIn, repo)
				failingErrs[repo] = err
				continue
			}
			mine[repo] = got[repo]
		}
		return mine, failingIn, failingErrs
	}

	results := make([][]PR, len(ghRepos))
	errs := make([]error, len(ghRepos))
	eachLimit(len(ghRepos), ghParallel, func(i int) {
		results[i], errs[i] = GH{repo: ghRepos[i]}.Mine()
	})
	for i, repo := range ghRepos {
		if errs[i] != nil {
			t.log.Printf("gh %s: %v", repo, errs[i])
			failingIn = append(failingIn, repo)
			failingErrs[repo] = errs[i]
			continue
		}
		mine[repo] = results[i]
	}
	return mine, failingIn, failingErrs
}

// taskPR is the PR b is delivered through, in full detail when open, and b's
// merged PRs; false when it has none or its detail can't be fetched and
// nothing older stands in.
func (t Ticker) taskPR(st *TickerState, b Task, mine map[string][]PR, inList, noted map[string]PR, owner func(PR) string) (PR, []PR, bool) {
	pr, merged, ok, _ := t.taskPRWithErr(st, b, mine, inList, noted, owner)
	return pr, merged, ok
}

func (t Ticker) taskPRWithErr(st *TickerState, b Task, mine map[string][]PR, inList, noted map[string]PR, owner func(PR) string) (PR, []PR, bool, error) {
	own, listed := repoPRs(t.cfg, b, mine)
	if !listed {
		old, ok := st.PRs[b.ID]
		old.Gate, old.DetailsFresh = nil, false // cached details are not merge evidence
		return old, st.MergedPRs[b.ID], ok, nil
	}
	byURL := map[string]PR{}
	for _, u := range NotedPRs(b.Notes) {
		if pr, ok := inList[u]; ok {
			byURL[u] = pr
		} else if pr, ok := noted[u]; ok {
			byURL[u] = pr
		}
	}
	pr, merged, ok := prForTask(b, t.cfg.BranchPrefix, own, byURL, owner)
	if !ok || pr.State != "OPEN" {
		return pr, merged, ok, nil
	}
	full, err := t.gh.View(pr.URL, true)
	if err == nil && !full.botReviewsResolved {
		err = t.gh.MarkBotReviews(&full)
	}
	if err == nil {
		full.DetailsFresh = true
		return full, merged, true, nil
	}
	t.log.Printf("gh pr view %d: %v", pr.Number, err)
	detailErr := fmt.Errorf("gh pr view %d: %w", pr.Number, err)
	old, ok := st.PRs[b.ID]
	if !ok || old.Number != pr.Number {
		// The list entry has no reviews or checks; recording it would make
		// the next good pass see every existing review as new.
		return PR{}, merged, false, detailErr
	}
	old.Gate, old.DetailsFresh = nil, false
	return old, merged, true, detailErr
}

// notedPRs looks up, by URL, the PRs active tasks' notes link that no repo
// listing holds: another repository's, or one past the listing's 100.
func (t Ticker) notedPRs(st *TickerState, active []Task, mine map[string][]PR, inList map[string]PR) map[string]PR {
	noted, _ := t.notedPRsWithErr(st, active, mine, inList)
	return noted
}

func (t Ticker) notedPRsWithErr(st *TickerState, active []Task, mine map[string][]PR, inList map[string]PR) (map[string]PR, error) {
	noted, err := nextNotedWithErr(t.cfg, st.Noted, active, mine, inList, t.gh.Lookup, t.log.Printf)
	st.Noted = noted
	return st.Noted, err
}

// nextNoted is notedPRs given the last pass's. Tasks link dozens of PRs, and a
// gh pr view each every pass spent most of the hourly GraphQL budget, so they
// come in one batched lookup, and a PR already seen merged, which can't
// change, isn't asked for again. When the lookup fails a PR keeps what the
// last pass found.
func nextNoted(cfg Config, prev map[string]PR, active []Task, mine map[string][]PR, inList map[string]PR, lookup func([]string) (map[string]PR, error), logf func(string, ...any)) map[string]PR {
	known, _ := nextNotedWithErr(cfg, prev, active, mine, inList, lookup, logf)
	return known
}

func nextNotedWithErr(cfg Config, prev map[string]PR, active []Task, mine map[string][]PR, inList map[string]PR, lookup func([]string) (map[string]PR, error), logf func(string, ...any)) (map[string]PR, error) {
	known := map[string]PR{}
	var want []string
	for _, b := range active {
		if _, listed := repoPRs(cfg, b, mine); !listed {
			continue
		}
		for _, u := range NotedPRs(b.Notes) {
			if _, ok := inList[u]; ok {
				continue
			}
			if _, ok := known[u]; ok || slices.Contains(want, u) {
				continue
			}
			if pr, ok := prev[u]; ok && pr.State == "MERGED" {
				known[u] = pr
				continue
			}
			want = append(want, u)
		}
	}
	if len(want) == 0 {
		return known, nil
	}
	got, err := lookup(want)
	if err != nil {
		logf("gh linked PRs: %v", err)
	}
	for _, u := range want {
		if pr, ok := got[u]; ok {
			known[u] = pr
		} else if pr, ok := prev[u]; ok && err != nil {
			known[u] = pr
		}
	}
	return known, err
}

// ghParallel bounds the gh calls a pass makes at once.
const ghParallel = 8

// eachLimit calls f(0..n-1), at most limit at a time, and waits for them.
func eachLimit(n, limit int, f func(int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			f(i)
		}()
	}
	wg.Wait()
}

// gatePRs fetches, in one query, the merge gate of every PR that is otherwise
// mergeable or a candidate for ready_for_review. A failed query clears the
// gate; cached approvals or thread counts are not evidence that the current PR
// is still safe to merge or free of unresolved review threads.
func (t Ticker) gatePRs(prs map[string]PR) {
	_ = t.gatePRsWithErr(prs)
}

func (t Ticker) gatePRsWithErr(prs map[string]PR) error {
	if !t.cfg.forgeEnabled() {
		applyGates(prs, nil)
		return nil
	}
	var want []PR
	for _, pr := range prs {
		c := summarizeChecksWith(pr.Checks, t.cfg.IgnoreChecks)
		if pr.DetailsFresh && (mergeable(&pr, c) || reviewGateCandidate(&pr, c)) {
			want = append(want, pr)
		}
	}
	if len(want) == 0 {
		applyGates(prs, nil)
		return nil
	}
	now := t.clock()
	gates, err := t.gh.Gates(want, now)
	if err != nil {
		t.log.Printf("gh merge gates: %v", err)
	}
	applyGates(prs, gates)
	return err
}

func applyGates(prs map[string]PR, gates map[string]MergeGate) {
	for id, pr := range prs {
		if g, ok := gates[pr.URL]; ok && pr.DetailsFresh {
			pr.Gate = &g
		} else {
			pr.Gate = nil
		}
		prs[id] = pr
	}
}

// repoPRs is the PR listing of the task's own repository, or false when
// listing it failed this pass.
func repoPRs(cfg Config, b Task, mine map[string][]PR) ([]PR, bool) {
	prs, ok := mine[filepath.Clean(cfg.repoFor(b))]
	return prs, ok
}

// prOwner names the active task whose branch a PR is on, or "". Branch names
// are per repository, so the PR must also be listed in that task's own
// repository, where the task itself finds it.
func prOwner(cfg Config, active []Task, mine map[string][]PR) func(PR) string {
	return func(pr PR) string {
		b, ok := taskForBranch(cfg.BranchPrefix, pr.Head, active)
		if !ok {
			return ""
		}
		own, _ := repoPRs(cfg, b, mine)
		if slices.ContainsFunc(own, func(p PR) bool { return p.URL == pr.URL }) {
			return b.ID
		}
		return ""
	}
}

func rank(g Group, id string) string { return fmt.Sprintf("%d-%s", int(g), id) }

// deskHealthRow is the desk session's Herdr sidebar row while Layer 2 or
// the router is in trouble, and only then: no row is published when
// health is fine, so the badge lapses with its tokens once things
// recover. The desk session gets no ordinary sidebar row; this badge is
// the one exception, ranking just under the coordinator's.
func deskHealthRow(cfg Config, h boardHealth, agents map[string]Agent) (sidebarRow, bool) {
	badge := h.badge()
	if badge == "" {
		return sidebarRow{}, false
	}
	desk, ok := agents[cfg.deskName()]
	if !ok || desk.PaneID == "" {
		return sidebarRow{}, false
	}
	return sidebarRow{
		Name: cfg.deskName(),
		Pane: desk.PaneID,
		Tokens: map[string]string{
			"sh_rank":  "!desk",
			"sh_state": badge,
		},
	}, true
}

// once runs one pass: sidebar rows, events, prompts to threads, a nudge to the
// coordinator, and closing up tasks that left the active set.
func (t Ticker) once(st *TickerState) error {
	now := t.clock()
	threads, allTasks, agents, agentsComplete, freshPRs, knownPRs, ghRefreshed, err := t.gatherAll(st, now)
	if err != nil {
		if threads != nil { // canonical Tasks read succeeded; agents are unknown
			pushThreads := decisionBatchPushable(t.cfg, threads) // decision_batch.go: held questions wait for their batch
			if notifyErr := reconcileDesktopWith(pushThreads, nil, t.cfg.Desktop, now, desktopSubmitter(t.cfg)); notifyErr != nil {
				t.log.Printf("desktop notifications: %v", notifyErr)
			}
			t.reconcileNotify(pushThreads, nil, now)
		}
		return err
	}
	// Only a pass that got its data counts: a ticker failing every pass shows
	// as late in `ticker status`.
	st.LastTick = now
	iv := intervalsOf(t.cfg)
	st.Intervals = &iv
	// Worktrees are listed with the PR pass, not every tick.
	if st.LastGH.Equal(now) {
		t.fixNames(st)
	}
	needsMe := map[string]bool{}
	for _, th := range threads {
		needsMe[agentName(th.Task.ID)] = th.Task.Status == StatusNeedsMe
	}
	relaunch := t.launchMismatch(threads)
	// Remove departed workers' notices before delivery, not just at the end
	// of this pass when leftActive clears their sidebar rows.
	outboxReady := true
	for id := range st.Threads {
		if _, active := needsMe[agentName(id)]; !active {
			if err := clearQueuedOutbox(agentName(id)); err != nil {
				t.log.Printf("outbox %s: %v", id, err)
				outboxReady = false
			}
		}
	}
	// Failed cleanup holds delivery, but must not halt inbox reconciliation
	// or the other ticker work. leftActive keeps failed snapshots for retry.
	if outboxReady {
		for _, name := range deliverOutbox(t.cfg, t.herdr, agents, needsMe, relaunch) {
			t.log.Printf("delivered queued brief to %s", name)
			if name == t.cfg.CoordinatorName && t.cfg.Delegated() {
				if err := stampDelegationsDelivered(time.Now()); err != nil {
					t.log.Printf("delegation delivery stamps: %v", err)
				}
			}
		}
	}
	var rows []sidebarRow
	var alertThreads []Thread
	var desktopMilestones []desktopMilestone
	current := map[string]bool{}
	promptedThisTick := map[string]bool{}
	liveTasks := map[string]bool{}
	for _, b := range allTasks {
		if b.Status != StatusClosed {
			liveTasks[b.ID] = true
		}
	}
	var quotaEnvCache *quotaEnv
	quotaResumesLeft := t.cfg.QuotaResume.maxPerTick()
	for i, th := range threads {
		id := th.Task.ID
		current[id] = true
		prev, seen := st.Threads[id]
		if th.Agent != nil && th.Agent.Status == "blocked" {
			th.Prompt = t.readPrompt(th.Agent)
		}
		if th.Agent != nil && th.Agent.Session.Agent == "pi" && (th.Agent.Backend != rpcBackend || th.Agent.Status == "idle") {
			th.Turn = piLastTurn(th.Agent)
		}
		if seen {
			th = t.holdWake(th, prev)
		}
		th = th.derive()
		opts := transitionOpts{
			debounce:   t.cfg.promptDebounce(),
			flap:       t.cfg.promptFlap(),
			reviewBump: t.cfg.reviewBumpAfter(),
		}
		out := transitionWith(th, prev, !seen, now, opts)
		threads[i] = th
		snap := snapshotWith(th, prev, now, opts, !seen)
		t.journalAuto(th, prev, seen, &snap, now)
		ciRes := t.handleCIRerun(th, prev, !seen, ghRefreshed, hasEventKind(out.Events, EventFailing), &snap, now)
		for _, p := range out.Prompts {
			if ciRes.SuppressFailing && isFailingChecksPrompt(p) {
				continue
			}
			snap.Pending = append(snap.Pending, p)
		}
		if ciRes.FailingPrompt != "" {
			snap.Pending = append(snap.Pending, ciRes.FailingPrompt)
		}
		t.relaunch(th, &snap, relaunch[agentName(id)], now)
		stallGuard := t.stallGuardFor(th, prev, relaunch[agentName(id)] || snap.Relaunch)
		stallPlan := planStallRetry(t.cfg.StallRetry, th, prev, !seen, now, stallGuard)
		// Model fallback and quota-reset resume (quotaresume.go). Scan the
		// session only when its last turn failed or a resume is unconfirmed;
		// a healthy worker costs nothing here. Unlike stall retry this adopts
		// a worker found already idle, which is the stranded shape itself.
		var quotaPlan quotaPlan
		if t.cfg.QuotaResume.enabled() && th.Agent != nil && (th.Turn.Failed() || (prev.QuotaResume != nil && !prev.QuotaResume.SentAt.IsZero())) {
			if quotaEnvCache == nil {
				env := loadQuotaEnv(t.cfg)
				quotaEnvCache = &env
			}
			scan := scanPiSessionForDeath(piSessionFile(th.Agent))
			if scan.death == nil && th.Agent.Backend == rpcBackend {
				var rpcSt rpcStatus
				if rpcLoad(filepath.Join(rpcDir(id), "status.json"), &rpcSt) == nil && rpcSt.SessionFile != "" {
					scan = scanPiSessionForDeath(rpcSt.SessionFile)
				}
			}
			role := roleImplementer
			if r, rerr := t.cfg.resolveRoleForTask(th.Task, ""); rerr == nil {
				role = r.Name
			}
			g := quotaGuard{Held: stallGuard.Held, Headless: stallGuard.Headless, Relaunching: stallGuard.Relaunching, Breaker: breakerTripped(id), Blockers: waitsOn(th.Task, liveTasks)}
			if scan.death != nil && th.Prompt == nil {
				if ask, ok, aerr := piAskOf(t.herdr.hostName(), th.Agent); ok && aerr == nil && ask != nil {
					g.LiveAsk = true
				}
			}
			quotaPlan = planQuotaResume(t.cfg.QuotaResume, th, prev.QuotaResume, scan, *quotaEnvCache, role, g, quotaResumesLeft > 0, now)
			if quotaPlan.Prompt != "" {
				quotaResumesLeft--
			}
		} else if prev.QuotaResume != nil && th.Turn != nil && !th.Turn.Failed() {
			snap.QuotaResume = nil
		}
		var threadEvents []Event
		for _, e := range out.Events {
			if (stallPlan.SuppressFinished || quotaPlan.Suppress) && e.Kind == EventFinished {
				continue
			}
			if ciRes.SuppressFailing && e.Kind == EventFailing {
				continue
			}
			threadEvents = append(threadEvents, e)
		}
		if ciRes.EmitFailing != nil {
			threadEvents = append(threadEvents, *ciRes.EmitFailing)
		}
		for _, e := range threadEvents {
			// A parsable approval prompt's event carries its tap links, so
			// what the coordinator relays to the operator is tappable as it stands;
			// a needs_me OPTIONS question's event carries its own.
			if e.Kind == EventNeedsYou && th.Prompt != nil {
				e.Summary += t.tapEventSuffix(th)
			} else if e.Kind == EventNeedsYou {
				e.Summary += t.tapQuestionEventSuffix(th)
			}
			if err := writeEvent(e); err != nil {
				t.log.Printf("inbox: %v", err)
			}
		}
		alertThreads = append(alertThreads, th)
		threadMilestones := transitionMilestones(th, prev, !seen)
		if quotaPlan.Milestone != nil {
			threadMilestones = append(threadMilestones, *quotaPlan.Milestone)
		}
		desktopMilestones = append(desktopMilestones, threadMilestones...)
		// Herdr's own toast is for transitions the notification pipeline
		// doesn't carry (a failed run, human review, unsafe auto-merge).
		// A merge or a ready PR already earns a card below, and the same
		// event arriving twice under two app names teaches the operator
		// to ignore both.
		announced := t.cfg.Desktop.enabled() && len(threadMilestones) > 0
		if out.Notify && !announced && desktopReason(th) == "" && classify(th) != GroupNeedsYou {
			if err := t.herdr.Notify(fmt.Sprintf("%s: %s", id, classify(th)), shortTitle(th.Task.Title, 60)); err != nil {
				t.log.Printf("desktop notification submission failed: %v", err)
			}
		}
		pendingDelivered := false
		if th.Agent != nil {
			// A needs_me thread waits on the user; typing into it would land
			// in the middle of that wait. Its prompts wait until it is answered.
			// A worker due a relaunch gets nothing else first (D8).
			if len(snap.Pending) > 0 && quotaPlan.Prompt == "" && !headlessOwned(id) && th.Task.Status != StatusNeedsMe && !relaunch[agentName(id)] && deliverable(snap, now, t.cfg.idle()) {
				text := strings.Join(snap.Pending, "\n\n")
				if _, err := promptPiAgent(t.herdr, *th.Agent, text); err != nil {
					t.log.Printf("prompt %s: %v", id, err)
				} else {
					t.log.Printf("prompted %s (%d item(s))", id, len(snap.Pending))
					snap.Pending = nil
					snap.ReadySince = time.Time{}
					pendingDelivered = true
					promptedThisTick[id] = true
				}
			}
		}
		if t.applyStallRetry(th, &snap, stallPlan, pendingDelivered, now) {
			promptedThisTick[id] = true
		}
		if quotaPlan.Next != nil || quotaPlan.Note != "" || quotaPlan.Event != nil {
			if t.applyQuotaResume(th, &snap, quotaPlan, pendingDelivered, now) {
				promptedThisTick[id] = true
			}
		} else if t.cfg.QuotaResume.enabled() && th.Agent != nil && th.Turn != nil {
			snap.QuotaResume = nil
		}
		th.quotaLine = ""
		if th.Agent == nil || th.Agent.Status != "working" {
			th.quotaLine = quotaWaitLine(snap.QuotaResume, now)
		}
		if th.Agent != nil {
			tokens := map[string]string{"sh_title": sidebarTitle(th), "sh_state": sidebarState(th), "sh_rank": rank(classify(th), id)}
			rows = append(rows, sidebarRow{Name: id, Pane: th.Agent.PaneID, Tokens: tokens})
		}
		st.Threads[id] = snap
	}
	// Delegated mode only: one health verdict for this pass drives the
	// stall flip (and its single toast each, through the milestone list
	// below) and the desk row's badge.
	var health boardHealth
	if t.cfg.delegated() {
		health = computeBoardHealth(t.cfg, now, agents)
		desktopMilestones = append(desktopMilestones, flipStalledDelegations(health.Stalled, now, t.log.Printf)...)
	}
	if err := reconcileInbox(alertThreads, t.tasks.Show); err != nil {
		t.log.Printf("inbox reconciliation: %v", err)
	}
	desktopMilestones = append(desktopMilestones, t.closedMilestones(st, current)...)
	pushThreads := decisionBatchPushable(t.cfg, alertThreads) // decision_batch.go: held questions wait for their batch
	if err := reconcileDesktopWith(pushThreads, desktopMilestones, t.cfg.Desktop, now, desktopSubmitter(t.cfg)); err != nil {
		t.log.Printf("desktop notifications: %v", err)
	}
	t.reconcileNotify(pushThreads, desktopMilestones, now)
	watchOutcomes := t.checkWatches(threads, agents, now)
	if coord, ok := agents[t.cfg.CoordinatorName]; ok {
		inbox, _ := readInbox()
		tokens := map[string]string{"sh_rank": coordinatorRank, "sh_title": "Coordinator", "sh_state": coordinatorLine(threads, len(inbox))}
		rows = append(rows, sidebarRow{Name: t.cfg.CoordinatorName, Pane: coord.PaneID, Tokens: tokens})
	}
	if row, ok := deskHealthRow(t.cfg, health, agents); ok {
		rows = append(rows, row)
	}
	// Set before leftActive clears departed panes, so a refresh can't bring
	// their tokens back.
	t.side.set(rows, time.Now())
	for id, prev := range st.Threads {
		if current[id] {
			continue
		}
		t.leftActive(st, id, prev, agents, now)
	}
	t.reapPanesWithAll(st, threads, allTasks, true, agents, agentsComplete, promptedThisTick, now)
	t.workerPanes(allTasks, agents, agentsComplete, now) // workers.go
	if verifyDue(t.cfg, *st, now) {
		t.verifyWithHealth(st, now)
	}
	if orphanFinishDue(t.cfg, *st, now) {
		t.orphanFinish(st, allTasks, agents, agentsComplete, now)
	}
	t.checkBlockers(st, allTasks, threads, agents, agentsComplete, freshPRs, knownPRs, ghRefreshed, promptedThisTick, relaunch, watchOutcomes, now)
	t.checkReviewLoops(threads, agents, agentsComplete, now)
	t.processJobs(st, threads, agents, now)
	t.checkSchedules(allTasks, now)
	t.runTickHooks(tickPass{Now: now, Threads: threads, AllTasks: allTasks, Agents: agents, AgentsComplete: agentsComplete}) // tickhooks.go
	t.reviveLayer2(st, agents, agentsComplete, now)                                                                          // coordinator_claude.go
	t.nudgeCoordinator(st, agents, now)
	// Delegated mode only: wake and watch the background coordinator when
	// it runs on pi-rpc,
	// escalate what this tick left human-gated in the inbox to the desk
	// session, clear what got resolved, and wake it.
	if t.cfg.delegated() {
		t.superviseCoordinatorExec(st, now)
		t.syncDeskEvents(alertThreads, now)
		t.nudgeDesk(st, agents, now)
	}
	return nil
}

func (t Ticker) verifyWithHealth(st *TickerState, now time.Time) {
	t.verifyWithEnv(st, liveVerifyEnv(t.cfg, t.herdr), now)
}

func (t Ticker) verifyWithEnv(st *TickerState, env verifyEnv, now time.Time) {
	loadVerifyStateInto(st)
	prevMarks := make(map[string]VerifyMark, len(st.Verified))
	for id, m := range st.Verified {
		cp := m
		cp.Evidence = maps.Clone(m.Evidence)
		prevMarks[id] = cp
	}
	st.LastVerify = now
	baseLinear := env.linear
	if t.linearPoll != nil {
		baseLinear = t.linearPoll
	}
	linearFailed := false
	env.linear = func(keys []string) (map[string]linearIssue, error) {
		issues, err := pollLinearWithBookmark(t.cfg, keys, &st.LastLinear, &st.LastLinearAttempt, now, baseLinear)
		if err != nil {
			linearFailed = true
		}
		return issues, err
	}
	lines, err := verifyPass(t.cfg, env, st, nil, true, now)
	if linearFailed && st.Verified != nil {
		for id, m := range st.Verified {
			prev, hadPrev := prevMarks[id]
			if !hadPrev {
				// First seen during a Linear outage: leave Linear watermark
				// empty so recovery re-verifies this task immediately.
				m.Linear = ""
				st.Verified[id] = m
				continue
			}
			m.Linear = prev.Linear
			if prevEv, hasLinearEv := prev.Evidence[evLinear]; hasLinearEv {
				if m.Evidence == nil {
					m.Evidence = map[string]evidence{}
				}
				m.Evidence[evLinear] = prevEv
			}
			if nonLinearEvidenceEqual(prev.Evidence, m.Evidence) {
				m.Line = prev.Line
				m.Acted = prev.Acted
			}
			st.Verified[id] = m
		}
	}
	for _, l := range lines {
		if t.log != nil {
			t.log.Print("verify ", strings.TrimPrefix(l, "verify: "))
		}
	}
	if errors.Is(err, errBudget) {
		st.LastVerify = now.Add(-t.cfg.verifyEvery() * 3 / 4)
	} else {
		if serr := saveVerifyState(*st); serr != nil && t.log != nil {
			t.log.Printf("verify state: %v", serr)
		}
		if err != nil && t.log != nil {
			t.log.Printf("verify: %v", err)
		}
	}
	st.Verified = nil
	st.VerifyRepos = nil
}

func nonLinearEvidenceEqual(a, b map[string]evidence) bool {
	countNonLinear := func(m map[string]evidence) int {
		n := 0
		for k := range m {
			if k != evLinear {
				n++
			}
		}
		return n
	}
	if countNonLinear(a) != countNonLinear(b) {
		return false
	}
	for k, va := range a {
		if k == evLinear {
			continue
		}
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func (t Ticker) reconcileNotify(threads []Thread, milestones []desktopMilestone, now time.Time) {
	var env notifyEnv
	if t.notifyEnv != nil {
		env = *t.notifyEnv
	} else {
		env = liveNotifyEnv(t.cfg, t.log.Printf)
	}
	if env.logf == nil && t.log != nil {
		env.logf = t.log.Printf
	}
	ctx := t.notifyCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := reconcileNotifyWith(ctx, t.cfg, env, threads, milestones, now, t.notifyWG); err != nil {
		t.log.Printf("notifications: %v", err)
	}
}

// launchMismatch is the ready workers, by agent name, still running with
// their kind's permission-bypass args. Workers never launch that way now,
// so this only tidies up workers started before the change. The ticker lists
// only this machine's agents, and remote workers never start with bypass.
func (t Ticker) launchMismatch(threads []Thread) map[string]bool {
	out := map[string]bool{}
	for _, th := range threads {
		a := th.Agent
		// A needs_me worker waits on the operator, and typing /exit into it would read as
		// an answer; it relaunches once answered and idle again. Native pi-rpc workers
		// have no Herdr pane or bypass args and are never relaunched through Herdr.
		if a == nil || a.Backend == rpcBackend || !agentReady(a) || th.Task.Status == StatusNeedsMe {
			continue
		}
		args := t.cfg.bypassArgs(a.Kind)
		if len(args) == 0 {
			continue
		}
		argv, err := t.herdr.ForegroundArgv(a.PaneID)
		if err != nil {
			t.log.Printf("launch mode of %s: %v", th.Task.ID, err)
			continue
		}
		if launchedWith(argv, args) {
			out[a.Name] = true
		}
	}
	return out
}

// launchedWith reports whether any of a pane's foreground processes was
// started with args, in order.
func launchedWith(argv [][]string, args []string) bool {
	for _, a := range argv {
		for i := 0; len(args) > 0 && i+len(args) <= len(a); i++ {
			if slices.Equal(a[i:i+len(args)], args) {
				return true
			}
		}
	}
	return false
}

// relaunch restarts a worker still running with permission-bypass args,
// in two passes: once it has been idle a while it is asked to exit, and on a
// later pass, its agent gone, it is resumed without them, keeping the
// conversation.
func (t Ticker) relaunch(th Thread, snap *Snapshot, due bool, now time.Time) {
	id := th.Task.ID
	switch {
	case th.Agent == nil && snap.Relaunch:
		snap.Relaunch = false
		mode := "without"
		// Pin to Herdr: relaunch only exits Herdr workers to drop
		// bypass_args, which pi-rpc never applies and must
		// not implicitly migrate from a legacy pane.
		if _, err := resumeWithBackend(t.cfg, t.herdr, []string{id}, "", "herdr", t.cfg.operatorName()); err != nil {
			t.log.Printf("relaunch %s: %v", id, err)
			_ = t.tasks.Note(id, "quartermaster could not relaunch the worker "+mode+" bypass args after it exited: "+err.Error()+"; `quartermaster resume "+id+"`")
			return
		}
		t.log.Printf("relaunched %s %s bypass args", id, mode)
		_ = t.tasks.Note(id, "quartermaster relaunched the worker "+mode+" its kind's bypass args")
	case due && th.Agent != nil && th.Agent.Backend != rpcBackend && deliverable(*snap, now, t.cfg.idle()):
		if err := t.herdr.Prompt(th.Agent.PaneID, "/exit"); err != nil {
			t.log.Printf("relaunch %s: exit: %v", id, err)
			return
		}
		t.log.Printf("relaunch %s: asked it to exit", id)
		snap.Relaunch = true
	case th.Agent != nil && !due && agentReady(th.Agent):
		snap.Relaunch = false
	}
}

// readPrompt is the approval prompt an agent shows, nil when there is none or
// it can't be read: a pi worker's ask over its control socket, else what its
// pane shows.
func (t Ticker) readPrompt(a *Agent) *ApprovalPrompt {
	if ask, ok, err := piAskOf(t.herdr.hostName(), a); ok {
		if err != nil {
			t.log.Printf("read %s's ask: %v", a.Name, err)
		}
		if ask != nil {
			p := ask.prompt()
			return &p
		}
		// Blocked on something else, such as an extension dialog: the screen
		// may show it.
	}
	pane := a.PaneID
	screen, err := t.herdr.Read(pane, promptReadLines, callTimeout)
	if err != nil {
		t.log.Printf("read prompt in %s: %v", pane, err)
		return nil
	}
	if p, ok := parsePrompt(screen); ok {
		return &p
	}
	return nil
}

// holdWake holds a needs_me thread whose agent woke after its question
// settled (holdNeedsMeWake) and logs what the transcript says woke it. The
// task's status is left alone either way: a prompt in the pane may be an
// answer or only a readiness check, and only the worker or an answer path
// can say which.
func (t Ticker) holdWake(th Thread, prev Snapshot) Thread {
	held := holdNeedsMeWake(th, prev)
	if !held.HeldWake || th.HeldWake {
		return held
	}
	id, since := th.Task.ID, prev.ReadySince.Format(time.RFC3339)
	switch prompted, known := promptedSince(th.Agent, prev.ReadySince); {
	case known && !prompted:
		t.log.Printf("%s woke at needs_me with no prompt since %s; holding needs_me", id, since)
	case known:
		t.log.Printf("%s was prompted at needs_me since %s; holding needs_me until an answer is recorded or the worker sets in_progress", id, since)
	default:
		t.log.Printf("%s woke at needs_me; holding needs_me until an answer is recorded or the worker sets in_progress", id)
	}
	return held
}

// leftActive handles a task that is no longer in_progress/needs_me/blocked:
// usually closed by its thread after the PR merged.
// closedMilestones is the work that finished without a PR to announce
// it. A task the ticker was following leaves the active set when it
// closes; if no merged PR was announced for it, that close is the only
// outcome there is, and it used to pass in silence. An expiry finished
// nothing, so it doesn't count, and a pass that closes a great many tasks
// at once is a bulk operation the operator just ran -- a clean slate
// shouldn't announce hundreds of finishes or evict the whole event feed.
func (t Ticker) closedMilestones(st *TickerState, current map[string]bool) []desktopMilestone {
	return closedMilestonesWith(st, current, t.tasks.Show, t.log.Printf)
}

func closedMilestonesWith(st *TickerState, current map[string]bool, show func(string) (Task, error), logf func(string, ...any)) []desktopMilestone {
	var departed []string
	for id := range st.Threads {
		if !current[id] {
			departed = append(departed, id)
		}
	}
	sort.Strings(departed)
	var out []desktopMilestone
	for _, id := range departed {
		prev := st.Threads[id]
		if prev.PRState == "MERGED" || len(prev.Merged) > 0 {
			continue
		}
		b, err := show(id)
		if err != nil || b.Status != StatusClosed || isExpiredClose(b) {
			continue
		}
		title := sanitizeDesktopLine(b.Title, 100)
		if title == "" || isOnlyRedacted(title) {
			title = id
		}
		out = append(out, desktopMilestone{
			Key:     desktopMilestoneKey(notifyReasonTaskDone, id, b.ClosedAt.UTC().Format(time.RFC3339Nano)),
			Task:    id,
			Reason:  notifyReasonTaskDone,
			Summary: title,
		})
	}
	if len(out) > 12 {
		logf("notifications: %d tasks closed in one pass; not announcing a bulk close task by task", len(out))
		return nil
	}
	return out
}

func (t Ticker) leftActive(st *TickerState, id string, prev Snapshot, agents map[string]Agent, now time.Time) {
	if err := clearQueuedOutbox(agentName(id)); err != nil {
		t.log.Printf("outbox %s: %v", id, err)
		return // keep the snapshot so the next pass retries cleanup
	}
	b, err := t.tasks.Show(id)
	if err != nil {
		t.log.Printf("show %s: %v", id, err)
		delete(st.Threads, id)
		return
	}
	a, hasAgent := agents[agentName(id)]
	if hasAgent {
		t.herdr.ClearState(a.PaneID)
	}
	// Mark for reaping even when this pass did not list the agent: the
	// planner keeps the mark through the grace window so a discovery
	// gap on the departure pass cannot leak the finished pane.
	reapPending := false
	if t.cfg.Reaper.enabled() {
		if mark, ok := closedReapMark(b, prev, now); ok {
			if hasAgent && a.PaneID != "" {
				mark = bindMark(mark, a)
				reapPending = a.Backend != rpcBackend
			}
			if st.PaneReaps == nil {
				st.PaneReaps = map[string]paneReapMark{}
			}
			st.PaneReaps[id] = mark
		}
	}
	if b.Status == StatusClosed {
		summary := fmt.Sprintf("%s closed", id)
		if prev.PRState == "MERGED" {
			summary += fmt.Sprintf(" after PR #%d merged", prev.PRNumber)
		}
		// A native worker comes first, whatever its role: resolve refuses
		// its reservation by design and the ticker never runs maintenance,
		// so the notice has to name the explicit cleanup (or say plainly
		// that there's nothing to clean up) instead.
		if suffix, native := rpcClosedSuffix(t.cfg, b); native {
			summary += suffix
		} else if role, rerr := t.cfg.resolveRoleForTask(b, ""); rerr == nil && !role.Worktree {
			if _, ok := hasRoleDir(id); ok {
				summary += fmt.Sprintf("; run `quartermaster resolve %s` to remove its role directory", id)
			} else {
				summary += "; its role directory is already removed"
			}
		} else {
			wt, _, werr := linkedWorktree(t.cfg, t.herdr, b)
			if werr == nil && wt == nil {
				summary += "; its worktree is already removed"
			} else if reapPending || (hasAgent && a.Focused) {
				// The finished pane is still inside its reap grace (or
				// the operator is looking at it): resolving now would
				// remove the workspace and worktree out from under it,
				// bypassing the grace and focus guards. The reaper
				// closes only the pane and preserves the worktree, so
				// leave removal to an explicit resolve.
				summary += fmt.Sprintf("; its pane closes after the reap grace; run `quartermaster resolve %s` to remove its worktree", id)
			} else if !breakerTripped(id) && prev.PRState == "MERGED" && (!hasAgent || agentReady(&a)) {
				if res, err := resolve(t.cfg, t.herdr, id, false); err != nil {
					summary += "; auto-resolve failed: " + err.Error()
				} else {
					summary += "; " + res
				}
			} else {
				summary += fmt.Sprintf("; run `quartermaster resolve %s` to remove its worktree", id)
			}
		}
		_ = writeEvent(Event{Task: id, Kind: "closed", Summary: summary, At: now})
	}
	delete(st.Threads, id)
}

func (t Ticker) checkWatches(threads []Thread, agents map[string]Agent, now time.Time) []watchCheckOutcome {
	var env WatchEnv
	if t.watchEnv != nil {
		env = *t.watchEnv
	} else {
		env = liveWatchEnv(t.cfg, t.herdr)
	}
	if env.Now == nil {
		env.Now = func() time.Time { return now }
	}
	if env.Logf == nil {
		env.Logf = t.log.Printf
	}
	outcomes, err := runWatchesPass(t.cfg, env, threads, agents, "", false)
	if err != nil {
		t.log.Printf("watches: %v", err)
		return nil
	}
	for _, o := range outcomes {
		switch o.Action {
		case "triggered":
			t.log.Printf("watch %s (%s) triggered: %s", o.Watch.ID, o.Watch.Task, o.Watch.Evidence)
		case "expired":
			t.log.Printf("watch %s (%s) expired", o.Watch.ID, o.Watch.Task)
		case "retired":
			t.log.Printf("watch %s (%s) retired: %s", o.Watch.ID, o.Watch.Task, o.Watch.Evidence)
		case "error":
			t.log.Printf("watch %s (%s) error (%d): %v", o.Watch.ID, o.Watch.Task, o.Watch.ConsecutiveErrors, o.Err)
		}
	}
	return outcomes
}

func (t Ticker) checkSchedules(allTasks []Task, now time.Time) {
	if len(t.cfg.Schedules) == 0 {
		return
	}
	var anchor time.Time
	if t.scheduleGate != nil {
		if !t.scheduleGate.lastAttempt.IsZero() && now.Sub(t.scheduleGate.lastAttempt) < time.Minute {
			return
		}
		anchor = t.scheduleGate.lastSuccess
		t.scheduleGate.lastAttempt = now
	}
	var env ScheduleEnv
	if t.scheduleEnv != nil {
		env = *t.scheduleEnv
	} else {
		env = liveScheduleEnv(t.cfg, t.herdr)
	}
	if env.now == nil {
		env.now = func() time.Time { return now }
	}
	if env.logf == nil && t.log != nil {
		env.logf = t.log.Printf
	}
	results, err := evaluateSchedulePass(t.cfg, env, allTasks, true, "", false, false, "ticker", anchor)
	if err != nil {
		if t.log != nil {
			t.log.Printf("schedules: %v", err)
		}
		return
	}
	if t.scheduleGate != nil {
		t.scheduleGate.lastSuccess = now
	}
	if t.log == nil {
		return
	}
	for _, r := range results {
		switch r.Outcome {
		case scheduleOutcomeCreated:
			t.log.Printf("schedule %s created %s", r.Name, r.TaskID)
		case scheduleOutcomeDispatched:
			t.log.Printf("schedule %s dispatched %s", r.Name, r.TaskID)
		case scheduleOutcomeSkippedActive:
			t.log.Printf("schedule %s skipped (active %s)", r.Name, r.ActiveTask)
		case scheduleOutcomeHeld:
			t.log.Printf("schedule %s created %s (auto_dispatch held: %s)", r.Name, r.TaskID, r.Reason)
		case scheduleOutcomeError:
			t.log.Printf("schedule %s error: %s", r.Name, r.Error)
		}
	}
}

func (t Ticker) nudgeCoordinator(st *TickerState, agents map[string]Agent, now time.Time) *piCoordinatorStatus {
	coord, ok := agents[t.cfg.CoordinatorName]
	if !ok {
		st.CoordReady = time.Time{}
		return nil
	}
	// Pi owns its editor/UI readiness. Never infer an empty draft from an
	// idle process, and never fall back to terminal input for notifications.
	if coord.Session.Agent == "pi" || (coord.Session.Agent == "" && t.cfg.layer2Kind() == "pi") {
		if t.cfg.Nudge {
			return t.nudgePiCoordinator(st, coord, now)
		}
		return nil
	}
	if !agentReady(&coord) {
		st.CoordReady = time.Time{}
	} else if st.CoordReady.IsZero() || coord.Seq != st.CoordSeq {
		st.CoordReady = now
	}
	st.CoordSeq = coord.Seq
	if !t.cfg.Nudge || st.CoordReady.IsZero() || now.Sub(st.CoordReady) < t.cfg.idle() {
		return nil
	}
	events, _ := readInbox()
	fresh := 0
	for _, e := range events {
		if e.At.After(st.LastNudge) {
			fresh++
		}
	}
	if fresh == 0 {
		return nil
	}
	msg := fmt.Sprintf("[quartermaster ticker: automated, not the user, approves nothing] %d new inbox item(s). Run `quartermaster context`.", fresh)
	if t.cfg.claudeLayer2() {
		// Everything since the last wake, in one prompt (coordinator_claude.go).
		if wake := claudeLayer2Wake(events, st.LastNudge, now); wake != "" {
			msg = wake
		}
	}
	msg = formatCoordinatorWakeupHeader(msg, t.cfg, now)
	if err := t.herdr.Prompt(coord.PaneID, msg); err != nil {
		t.log.Printf("nudge: %v", err)
		return nil
	}
	st.LastNudge = now
	st.CoordReady = time.Time{}
	return nil
}

func pidPath() string { return filepath.Join(stateDir(), "ticker.pid") }
func logPath() string { return filepath.Join(stateDir(), "ticker.log") }

// socketFile records the herdr socket the running ticker follows.
func socketFile() string { return filepath.Join(stateDir(), "ticker.socket") }

// nameFile records which tool the running ticker is. A ticker without one is
// a shepherd ticker, and one named flatcircle or kelpie that tool's ticker,
// from before a rename, still running the old binary.
func nameFile() string { return filepath.Join(stateDir(), "ticker.name") }

const tickerName = toolName

// runningLegacy reports whether the running ticker predates quartermaster: a
// state dir migrated under a live flatcircle, kelpie or shepherd ticker carries
// its pid and socket files over, and that ticker would otherwise be kept as if it were
// current.
func runningLegacy() bool {
	b, err := os.ReadFile(nameFile())
	return err != nil || strings.TrimSpace(string(b)) != tickerName
}

// runningTool names the tool the running ticker is: shepherd's tickers
// recorded no name.
func runningTool() string {
	b, err := os.ReadFile(nameFile())
	if name := strings.TrimSpace(string(b)); err == nil && name != "" {
		return name
	}
	return "shepherd"
}

func readSocketFile() string {
	b, err := os.ReadFile(socketFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// runningSocket is the socket the running ticker follows, "" if it is not
// running or predates socketFile.
func runningSocket() string {
	if runningPID() == 0 {
		return ""
	}
	return readSocketFile()
}

func sameSocket(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// socketWarning explains why the ticker may not see the coordinator: it follows
// ticker, herdr_socket names configured, and the caller runs on here ("" outside
// herdr). "" when nothing is off or the ticker's socket is unknown.
func socketWarning(ticker, configured, here string) string {
	switch {
	case ticker == "":
		return ""
	case here != "" && !sameSocket(ticker, here):
		return fmt.Sprintf("the ticker follows the herdr server at %s, not this one (%s), so it sees none of the agents here; set herdr_socket = %q in %s and run `quartermaster ticker start`", ticker, here, here, filepath.Join(configDir(), "config.toml"))
	case !sameSocket(ticker, configured):
		return fmt.Sprintf("the ticker follows %s but herdr_socket is %s; run `quartermaster ticker start` to move it", ticker, configured)
	}
	return ""
}

func runningPID() int {
	b, err := os.ReadFile(pidPath())
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 || syscall.Kill(pid, 0) != nil || !isTicker(pid) {
		return 0
	}
	return pid
}

// isTicker reports whether pid is a `quartermaster ticker run`, so a stale pid file
// whose pid was reused never gets another process signalled. Without ps it
// trusts the pid file.
func isTicker(pid int) bool {
	if pid == os.Getpid() {
		return true
	}
	if raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline")); err == nil && len(raw) > 0 {
		args := strings.ReplaceAll(strings.TrimRight(string(raw), "\x00"), "\x00", " ")
		return tickerArgs(args)
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "args=").Output()
	if err != nil {
		var exit *exec.ExitError
		return !errors.As(err, &exit)
	}
	return tickerArgs(string(out))
}

func tickerArgs(args string) bool {
	return strings.HasSuffix(strings.TrimSpace(args), " ticker run")
}

func tickerRun(cfg Config) error {
	defer closeRuntimeStores()
	if pid := runningPID(); pid != 0 && pid != os.Getpid() {
		return fmt.Errorf("ticker already running (pid %d)", pid)
	}
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(pidPath(), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return err
	}
	defer os.Remove(pidPath())
	if err := os.WriteFile(socketFile(), []byte(cfg.coordSocket()), 0o644); err != nil {
		return err
	}
	defer os.Remove(socketFile())
	if err := os.WriteFile(nameFile(), []byte(tickerName), 0o644); err != nil {
		return err
	}
	defer os.Remove(nameFile())
	f, err := os.OpenFile(logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	logger := log.New(f, "", log.LstdFlags)
	logger.Printf("ticker %s started, every %s, on %s", version, cfg.tick(), cfg.coordSocket())
	t := newTicker(cfg, logger)
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()
	notifyCtx, cancelNotify := context.WithCancel(context.Background())
	defer cancelNotify()
	var notifyWG sync.WaitGroup
	t.notifyCtx = notifyCtx
	t.notifyWG = &notifyWG
	if ln := tickerTapServer(cfg, func() (net.Listener, error) {
		return startTapServerWithConfig(cfg, livePromptEnv(cfg, t.herdr), liveTapInboxEnv(cfg, t.herdr), logger.Printf)
	}, logger.Printf); ln != nil {
		defer ln.Close()
	}
	done := make(chan struct{})
	defer close(done)
	go t.side.run(done)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	timer := time.NewTicker(cfg.tick())
	defer timer.Stop()
	var lastQuota time.Time
	routerCfg := cfg
	var store tickerStateStore
	for {
		st := store.load()
		tickErr := t.once(&st)
		if tickErr != nil {
			logger.Printf("tick: %v", tickErr)
			store.invalidate()
		}
		// Keep the pi quota router's extensions, config and snapshot fresh for
		// sessions already running and new launches; a launch writes them too.
		// Reload config.toml on each refresh so router edits and worker_backend
		// changes apply live without restarting the ticker, keeping the last
		// known-good config on parse/validation error.
		if now := time.Now(); now.Sub(lastQuota) >= time.Minute {
			lastQuota = now
			refreshTickerConfig(&t, &routerCfg, loadConfig, now, logger.Printf)
		}
		if tickErr == nil {
			if _, err := store.save(st); err != nil {
				logger.Printf("state: %v", err)
				store.invalidate()
			}
		}
		var pgWake <-chan struct{}
		if rt, ok, err := openRuntimePG(loopCtx); err == nil && ok {
			if ln, lerr := rt.tickerListener(); lerr == nil {
				pgWake, _ = ln.Subscribe(loopCtx)
			}
		}
		select {
		case <-sig:
			logger.Printf("ticker stopping")
			cancelLoop()
			cancelNotify()
			notifyWG.Wait()
			return nil
		case <-pgWake:
			// Brief coalesce so rapid multi-row transactions collapse into one tick.
			coalesce := time.NewTimer(100 * time.Millisecond)
			select {
			case <-sig:
				coalesce.Stop()
				logger.Printf("ticker stopping")
				cancelLoop()
				cancelNotify()
				notifyWG.Wait()
				return nil
			case <-coalesce.C:
			}
		case <-timer.C:
		}
	}
}

// tickerTapServer starts the tap endpoint inside the ticker, which it rides
// unless [tap] standalone hands it to its own service (supervised_service.go),
// and returns its listener. A bind failure (no tailnet, port taken) leaves
// the ticker running and taps off.
func tickerTapServer(cfg Config, start func() (net.Listener, error), logf func(string, ...any)) net.Listener {
	if !cfg.Tap.Enabled {
		return nil
	}
	if cfg.Tap.Standalone {
		logf("tap: [tap] standalone is set: the web server runs as its own service (%s), not in the ticker", tapServiceUnit)
		return nil
	}
	ln, err := start()
	if err != nil {
		logf("tap: %v (approval taps unavailable)", err)
		return nil
	}
	return ln
}

// refreshPiRouter keeps the embedded pi extension, router.json and quota.json
// current on the ticker's periodic pass. It reloads config.toml via load before
// writing router.json so configuration edits take effect without restarting the
// ticker; if load fails (for example during an in-progress edit), it logs the
// error, keeps *lastGood intact, and preserves any existing router.json on disk.
func refreshPiRouter(lastGood *Config, load func() (Config, error), now time.Time, logf func(string, ...any)) {
	if _, err := piExtensionFile(); err != nil {
		logf("pi extension: %v", err)
	}
	if fresh, err := load(); err != nil {
		logf("pi router config reload: %v (keeping last known-good config)", err)
		if _, statErr := os.Stat(piRouterConfigPath()); errors.Is(statErr, fs.ErrNotExist) {
			if _, werr := lastGood.writePiRouterConfig(); werr != nil {
				logf("pi router config: %v", werr)
			}
		}
	} else {
		*lastGood = fresh
		if _, err := lastGood.writePiRouterConfig(); err != nil {
			logf("pi router config: %v", err)
		}
	}
	if err := writeQuotaSnapshotChecked(now); err != nil {
		logf("quota snapshot: %v", err)
	}
	// The budget's early warning, once per provider window, from the
	// snapshot just written.
	if snap, err := readQuotaSnapshot(); err == nil {
		fired, aerr := alertQuotaBudget(lastGood.Desktop, snap, now, func(title, body string) desktopResult {
			return desktopSubmitter(*lastGood)(desktopNotification{Title: title, Body: body})
		})
		for _, w := range fired {
			logf("quota budget: %s", w)
		}
		if aerr != nil {
			logf("quota budget alerts: %v", aerr)
		}
	}
}

func normalizeWorkerBackend(v string) string {
	if v == "" {
		return "herdr"
	}
	return v
}

// applyHotReload updates only hot-reloadable fields on t.cfg from a freshly
// loaded Config, leaving startup-bound fields (store, tap, delegated mode,
// intervals, repo bindings) untouched.
func (t *Ticker) applyHotReload(fresh Config, logf func(string, ...any)) {
	if fresh.WorkerBackend != "" && fresh.WorkerBackend != "herdr" && fresh.WorkerBackend != rpcBackend {
		if logf != nil {
			logf("ticker config reload: ignoring unknown worker_backend %q (keeping %s)", fresh.WorkerBackend, normalizeWorkerBackend(t.cfg.WorkerBackend))
		}
		return
	}
	prev := normalizeWorkerBackend(t.cfg.WorkerBackend)
	next := normalizeWorkerBackend(fresh.WorkerBackend)
	t.cfg.WorkerBackend = fresh.WorkerBackend
	if prev != next && logf != nil {
		logf("ticker config reload: worker_backend %s -> %s", prev, next)
	}
}

// refreshTickerConfig runs the periodic pi-router refresh and hot-reloads
// worker_backend on t.cfg when load succeeds. On parse/validation error it
// leaves t.cfg and *routerCfg at their last known-good values.
func refreshTickerConfig(t *Ticker, routerCfg *Config, load func() (Config, error), now time.Time, logf func(string, ...any)) {
	reloaded := false
	trackedLoad := func() (Config, error) {
		fresh, err := load()
		if err == nil {
			reloaded = true
		}
		return fresh, err
	}
	refreshPiRouter(routerCfg, trackedLoad, now, logf)
	if reloaded && t != nil {
		t.applyHotReload(*routerCfg, logf)
	}
}

// tickerSubcommands are what `quartermaster ticker <sub>` takes in main.go.
var tickerSubcommands = map[string]bool{"run": true, "start": true, "stop": true, "status": true, "notifications": true}

// tickerUnit is the ticker's service manager when `quartermaster ticker
// service install` has put the ticker under one (supervised_service.go), and
// nil otherwise. With it, start and stop go through the service manager
// rather than a detached process and a signal, so no second ticker starts
// beside the service's and a stopped one is not restarted. Tests replace it.
var tickerUnit = func() *serviceManager {
	if !tickerService.installedOn(defaultPlatform) {
		return nil
	}
	m := tickerService.manager(defaultPlatform)
	return &m
}

// tickerUnitStartWait is how long tickerStart waits for a ticker its service
// manager started to write its pid file.
var tickerUnitStartWait = 5 * time.Second

func tickerStart(cfg Config) error {
	unit := tickerUnit()
	if pid := runningPID(); pid != 0 {
		sock := runningSocket()
		outside := false
		if unit != nil {
			st := unit.state()
			outside = st.Known && st.PID != pid
		}
		switch {
		case runningLegacy():
			fmt.Printf("the ticker is %s's, from before the rename; restarting it as %s\n", runningTool(), toolName)
		case outside:
			fmt.Printf("the ticker runs outside %s; restarting it under the service\n", unit.name())
		case sock != "" && sameSocket(sock, cfg.coordSocket()):
			fmt.Println("ticker already running")
			return nil
		default:
			// herdr_socket changed since it started, or an older version started
			// it on whichever server ran startup: follow the configured server.
			if sock == "" {
				sock = "an unknown herdr server"
			}
			fmt.Printf("the ticker is on %s, not %s; restarting it\n", sock, cfg.coordSocket())
		}
		if err := tickerStop(); err != nil {
			return err
		}
	}
	if unit != nil {
		if err := unit.start(); err != nil {
			return err
		}
		// The service manager answers once the process exists, before the
		// ticker has written its pid file.
		for deadline := time.Now().Add(tickerUnitStartWait); runningPID() == 0 && time.Now().Before(deadline); {
			time.Sleep(100 * time.Millisecond)
		}
		pid := runningPID()
		if pid == 0 {
			return fmt.Errorf("%s started, but the ticker is not running; see %s and %s", unit.name(), unit.logHint(), logPath())
		}
		fmt.Printf("ticker started by %s\n", unit.name())
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, "ticker", "run")
	// The ticker serves both delegated layers: whichever layer started it,
	// it and what it launches are neither.
	cmd.Env = slices.DeleteFunc(withoutLayerEnv(os.Environ()), func(kv string) bool { return strings.HasPrefix(kv, deskLaneEnv+"=") }) // nor is it a desk lane
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return err
	}
	fmt.Println("ticker started")
	return cmd.Process.Release()
}

func tickerStop() error {
	pid := runningPID()
	if unit := tickerUnit(); unit != nil {
		// Also with no ticker running: a unit waiting to restart one is
		// stopped too.
		stopErr := unit.stop()
		switch {
		case pid == 0 && stopErr != nil:
			// A unit waiting to restart a ticker would bring one back.
			return fmt.Errorf("ticker not running, but %s could not be stopped and may start one: %w", unit.name(), stopErr)
		case pid == 0:
			fmt.Println("ticker not running")
			return nil
		case runningPID() != pid:
			fmt.Printf("ticker stopped by %s\n", unit.name())
			return nil
		case stopErr != nil:
			fmt.Fprintf(os.Stderr, "quartermaster: %v; stopping the ticker by its pid\n", stopErr)
		}
		// It runs outside the service, or the service manager could not be
		// reached. The ticker exits 0 on SIGTERM, which the service's
		// restart-on-failure leaves alone.
	}
	if pid == 0 {
		fmt.Println("ticker not running")
		return nil
	}
	if err := tickerSignalStop(pid); err != nil {
		return err
	}
	fmt.Println("ticker stopped")
	return nil
}

// tickerSignalStop stops the ticker running as pid and waits for it to go.
func tickerSignalStop(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	// A pass can sit in a slow bd, gh or herdr call before it sees SIGTERM.
	for i := 0; i < 300 && runningPID() != 0; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if runningPID() == pid {
		return fmt.Errorf("ticker (pid %d) did not stop within 30s", pid)
	}
	return nil
}

// tickerStatusReport is `ticker status`, both renderings: the text a
// person reads, and --json with the pid, socket, log path and exact pass
// stamps a script or a debugging session wants.
type tickerStatusReport struct {
	Running    bool      `json:"running"`
	PID        int       `json:"pid,omitempty"`
	Socket     string    `json:"herdr_socket,omitempty"`
	Log        string    `json:"log"`
	Service    string    `json:"service,omitempty"`
	Supervised bool      `json:"supervised,omitempty"`
	Legacy     bool      `json:"legacy,omitempty"`
	LastTick   time.Time `json:"last_tick,omitzero"`
	LastGH     time.Time `json:"last_gh,omitzero"`
	LastNudge  time.Time `json:"last_nudge,omitzero"`
	LastVerify time.Time `json:"last_verify,omitzero"`
	Warnings   []string  `json:"warnings,omitempty"`

	ages string // the pass ages in words, for the text
}

func buildTickerStatus(cfg Config, now time.Time) tickerStatusReport {
	rep := tickerStatusReport{Log: logPath()}
	if pid := runningPID(); pid != 0 {
		rep.Running, rep.PID, rep.Socket, rep.Legacy = true, pid, runningSocket(), runningLegacy()
		st := loadState()
		rep.LastTick, rep.LastGH, rep.LastNudge, rep.LastVerify = st.LastTick, st.LastGH, st.LastNudge, st.LastVerify
		rep.ages = statusAges(st, now)
		rep.Warnings = append(rep.Warnings, statusWarnings(cfg, st, now)...)
		if rep.Socket == "" {
			rep.Warnings = append(rep.Warnings, "it doesn't say which herdr server it follows (started by an older version); run `"+toolName+" ticker start` to restart it")
		}
		if rep.Legacy {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("it is %s's ticker, from before the rename; run `%s ticker start` to restart it as %s", runningTool(), toolName, toolName))
		}
		if w := socketWarning(runningSocket(), cfg.coordSocket(), os.Getenv("HERDR_SOCKET_PATH")); w != "" {
			rep.Warnings = append(rep.Warnings, w)
		}
		if unit := tickerUnit(); unit != nil {
			rep.Service = unit.name()
			switch st := unit.state(); {
			case st.Known && st.PID == pid:
				rep.Supervised = true
			case st.Known:
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is installed but this ticker runs outside it; run `%s ticker start` to move it under the service", unit.name(), toolName))
			}
		}
	} else if unit := tickerUnit(); unit != nil {
		rep.Service = unit.name()
	}
	// Any long-running unit an install left on an old build (units.go).
	rep.Warnings = append(rep.Warnings, staleUnitWarnings(cfg)...)
	return rep
}

// render is `ticker status` for a person: running or not, when each pass
// last ran, and every warning in full. The socket and log path appear only
// when something is wrong, because that's when they're needed; --json
// always has them.
func (rep tickerStatusReport) render() string {
	var b strings.Builder
	if !rep.Running {
		fmt.Fprintln(&b, "ticker not running")
		if rep.Service != "" {
			fmt.Fprintf(&b, "%s is installed; `%s ticker start` starts it\n", rep.Service, toolName)
		} else {
			fmt.Fprintf(&b, "`%s ticker start` starts it\n", toolName)
		}
	} else {
		line := "ticker running"
		if rep.Supervised {
			line += ", supervised by " + rep.Service
		}
		fmt.Fprintln(&b, line)
		fmt.Fprintln(&b, rep.ages)
	}
	for _, w := range rep.Warnings {
		fmt.Fprintln(&b, "warning: "+w)
	}
	if rep.Running && len(rep.Warnings) > 0 {
		fmt.Fprintf(&b, "log: %s\n", rep.Log)
	}
	return b.String()
}

func tickerStatus(cfg Config) {
	fmt.Print(buildTickerStatus(cfg, time.Now()).render())
}

func tickerStatusCmd(cfg Config, asJSON bool, out io.Writer) error {
	rep := buildTickerStatus(cfg, time.Now())
	if asJSON {
		return writeJSONIndent(out, rep)
	}
	_, err := io.WriteString(out, rep.render())
	return err
}

// Inbox: one JSON file per event; handled ones move to inbox/done.
func inboxDir() string { return filepath.Join(stateDir(), "inbox") }

func writeEvent(e Event) error {
	if e.Clears == nil {
		e.Clears = defaultInboxCondition(e)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sev, cerr := storeConvert[store.InboxEvent](e)
		if cerr != nil {
			return cerr
		}
		_, werr := rt.ops.WriteInboxEvent(context.Background(), sev)
		return werr
	}
	if err := os.MkdirAll(inboxDir(), 0o700); err != nil {
		return err
	}
	return rpcSave(filepath.Join(inboxDir(), inboxEventFileName(e)), e)
}

// inboxEventFileName is the file writeEvent stores e in.
func inboxEventFileName(e Event) string {
	return fmt.Sprintf("%d-%s-%s.json", e.At.UnixNano(), agentName(e.Task), e.Kind)
}

type InboxItem struct {
	Event
	File string `json:"-"`
}

func readInbox() ([]InboxItem, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListInbox(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		items := make([]InboxItem, 0, len(list))
		for _, raw := range list {
			ev, cerr := storeConvert[Event](raw.InboxEvent)
			if cerr != nil {
				return nil, cerr
			}
			items = append(items, InboxItem{Event: ev, File: raw.ID})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
		return items, nil
	}
	entries, err := os.ReadDir(inboxDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []InboxItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(inboxDir(), e.Name()))
		if err != nil {
			continue
		}
		var it InboxItem
		if json.Unmarshal(b, &it.Event) == nil {
			it.File = e.Name()
			items = append(items, it)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
	return items, nil
}

// inboxDone retains the bulk CLI: all items, or matching task IDs/filenames.
// Interactive views use inboxDoneFiles instead, with the files they displayed.
func inboxDone(tasks []string) (int, error) {
	items, err := readInbox()
	if err != nil {
		return 0, err
	}
	want := map[string]bool{}
	for _, b := range tasks {
		want[b] = true
	}
	var files []string
	for _, it := range items {
		if len(want) == 0 || want[it.Task] || want[it.File] {
			files = append(files, it.File)
		}
	}
	return inboxDoneFiles(files)
}

func (t Ticker) fixNames(st *TickerState) {
	active, err := t.tasks.Active()
	if err != nil {
		return
	}
	// All agents, unnamed ones included: gather only keeps named agents.
	list, err := t.herdr.Agents()
	if err != nil {
		return
	}
	wts := map[string][]Worktree{}
	for _, repo := range t.cfg.allRepos() {
		if list, err := t.herdr.Worktrees(repo); err == nil {
			wts[filepath.Clean(repo)] = list
		}
	}
	coordinator := ""
	for _, a := range list {
		if a.Name == t.cfg.CoordinatorName {
			coordinator = a.WorkspaceID
		}
	}
	for _, r := range nameFixes(t.cfg, active, list, st.PRs, wts) {
		if err := t.herdr.Rename(r.Pane, r.To); err != nil {
			t.log.Printf("rename %s: %v", r.Pane, err)
			continue
		}
		why := "it is the only agent in that task's worktree"
		if isLegacyName(r.From) && r.To == t.cfg.CoordinatorName {
			why = "the coordinator's name before the rename to " + toolName
			moveQueuedBrief(r.From, r.To)
			for _, a := range list {
				if a.PaneID == r.Pane {
					coordinator = a.WorkspaceID
				}
			}
		}
		t.log.Printf("renamed %s from %q to %s: %s", r.Pane, r.From, r.To, why)
	}
	// A rename (kelpie, flatcircle) left the coordinator's workspace labelled with an old
	// name; it follows the coordinator here.
	if relabelCoordinatorWorkspace(t.herdr, coordinator) {
		t.log.Printf("relabelled the coordinator's workspace %s to %s", coordinator, toolName)
	}
}

// `quartermaster tick`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "tick", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		if _, _, _, err := parseGenericFlags(env.Name, args); err != nil {
			return err
		}
		var store tickerStateStore
		st := store.load()
		t := newTicker(cfg, log.New(os.Stderr, "", log.LstdFlags))
		if err := t.once(&st); err != nil {
			return err
		}
		_, err := store.save(st)
		return err
	}})
}
