package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Automatic fallback and quota-reset resume for pi workers.
//
// Pi's router (pi/router.ts) already falls through inside a live session:
// when a request fails on quota, pi retries it a few times over a few
// seconds and the router cools the subscription pool that failed and picks
// the next healthy model in the chain. The gap is everything after those
// retries run out. A chain pinned to one model, a chain whose every pool is
// spent, a chain longer than pi's retry count, or a pin all end the same
// way: the turn dies on a spend limit, the worker sits idle in its session,
// and nothing ever sends it a new turn. Workers stayed idle for most of a
// day that way, and a human noticed.
//
// So the ticker closes that gap, and only that gap. It never picks a model
// itself: nudging the same session is what preserves the conversation, the
// worktree and the task state, and the router makes the actual choice at
// the new turn boundary, under the seat, pin and budget rules it already
// owns. The ticker's job is deciding when a nudge can possibly help:
//
//   - Somewhere to go: the chain the session routes through has a pool that
//     isn't cooled down, so the worker resumes now and the router falls
//     through to it. This also covers a chain fixed after the death (a pin
//     cleared, a model restored), because the ticker reads router.json —
//     the file the router itself reads — on every pass rather than
//     remembering the chain the worker died under.
//   - Nowhere to go: the worker parks until the earliest pool comes back,
//     on the reset the provider named ("resets Dec 23, 12am", "resets
//     1:40pm") rather than a blind poll, plus a per-task jitter so a fleet
//     that died together doesn't all return in the same second.
//
// Which work may move is the heart of it. Only an in_progress pi worker
// whose last turn died on a model error is eligible, and the ticker
// re-checks that on every pass, so a task paused, closed, blocked on a
// dependency, parked on a needs_me question, held, snoozed behind a
// tripped circuit breaker, or waiting at an approval prompt is never
// resurrected — including one that changed state while it was parked here.
//
// Falling through is also wrong in a few shapes, and the chain the ticker
// evaluates says so rather than a second policy table: a router pin is a
// chain of one, a session that selected a physical model (which is how a
// reviewer gets a model of its own, different from the workers') is a
// chain of one, and a frontier role evaluates the worker chain while
// routine work evaluates the routine chain, so a reviewer can't quietly
// land on a cheap seat and routine work can fall anywhere its chain goes.

const (
	defaultQuotaMaxResumes  = 8
	defaultQuotaMaxPerTick  = 3
	quotaResumeLostAfter    = 10 * time.Minute
	quotaParkNotifyAfter    = 6 * time.Hour
	quotaMaxResetDuration   = 30 * 24 * time.Hour
	journalQuotaResume      = "quota_resume"
	desktopReasonQuotaPark  = "quota_parked"
	desktopReasonModelAuth  = "model_auth"
	eventQuotaWaitCondition = "quota_wait"
)

// EventQuotaWait is the inbox notice for a worker parked until quota
// returns, or stopped on a model error the ticker couldn't recover. It
// clears itself once the worker is working again or its last turn moves on
// (inbox.go), so the coordinator never has to tidy up after a resume.
const EventQuotaWait EventKind = "quota_wait"

// QuotaResumeConfig is [quota_resume] in config.toml.
type QuotaResumeConfig struct {
	// MaxResumes is the most automatic nudges one episode gets — consecutive
	// model-dead turns with no healthy turn between them — before the ticker
	// stops and hands the worker to the operator. A provider that names its
	// reset is worth believing a few times; one still dead after this many
	// resets, backoffs and fallthroughs has something else wrong with it.
	// 0 disables automatic fallback and resume entirely. Default: 8.
	MaxResumes int `toml:"max_resumes"`
	// MaxPerTick is how many parked workers one ticker pass may resume, on
	// top of the per-task jitter. It paces a fleet coming back at a shared
	// reset; it never starves anyone, because a worker it holds back is
	// simply ready again on the next pass. Default: 3.
	MaxPerTick int `toml:"max_per_tick"`
}

func (c QuotaResumeConfig) enabled() bool { return c.MaxResumes > 0 }

func (c QuotaResumeConfig) maxPerTick() int {
	if c.MaxPerTick <= 0 {
		return defaultQuotaMaxPerTick
	}
	return c.MaxPerTick
}

func (c Config) validateQuotaResume() error {
	if c.QuotaResume.MaxResumes < 0 {
		return fmt.Errorf("[quota_resume] max_resumes %d is negative; use 0 to disable", c.QuotaResume.MaxResumes)
	}
	if c.QuotaResume.MaxPerTick < 0 {
		return fmt.Errorf("[quota_resume] max_per_tick %d is negative", c.QuotaResume.MaxPerTick)
	}
	return nil
}

// The model errors a dead turn can carry. They want different responses, so
// the ticker keeps them apart where pi/router.ts only needs "may a retry
// switch provider": a spend limit that names its reset parks for days
// without complaint, a rate limit or an outage backs off in minutes, and
// an expired sign-in goes to the operator at once, because waiting won't
// fix it and parking it quietly for days is exactly the failure this file
// exists to prevent.
const (
	modelErrorQuota       = "quota"       // spend, usage or quota limit
	modelErrorRateLimit   = "rate_limit"  // 429, too many requests, resource exhausted
	modelErrorUnavailable = "unavailable" // 529/503, overloaded, provider down
	modelErrorAuth        = "auth"        // expired or invalid credentials
)

var (
	modelQuotaRE = regexp.MustCompile(`(?i)spend[ _-]?limit|usage[ _-]?limit|\bquota\b|insufficient[ _-]?credits|out of credits|credit balance`)
	modelAuthRE  = regexp.MustCompile(`(?i)\b401\b|\bunauthorized\b|authentication[ _-]?(?:error|failed|required)|invalid[ _-]?api[ _-]?key|re-?authenticate|sign in again|\btoken\s+(?:has\s+)?expired\b|\b(?:auth(?:entication)?|access|refresh|bearer|oauth|session|api)[ _-]?token\b[^.\n]{0,30}\b(?:expired|invalid|revoked)\b|\b(?:expired|invalid|revoked)\s+(?:auth(?:entication)?|access|refresh|bearer|oauth|session|api)[ _-]?token\b|credentials?\s+(?:have\s+|has\s+)?(?:expired|invalid)|login required|not logged in`)
	modelRateRE  = regexp.MustCompile(`(?i)\b429\b|rate[ _-]?limit|resource[ _-]?exhausted|too many requests`)
	modelDownRE  = regexp.MustCompile(`(?i)\b(?:529|503|502|504)\b|overloaded|service unavailable|provider.{0,30}unavailable|bad gateway|gateway timeout|upstream.{0,30}(?:unavailable|timeout|error)|connection (?:reset|refused)|network error`)
)

// classifyModelError is the kind of model error a turn died on, "" when it
// isn't one. Context overflow deliberately isn't one (compaction fixes it
// on the same model), and neither is a transient ACP stall, which
// stallretry.go already owns, nor an abort with nothing to say for itself.
func classifyModelError(errorText string) string {
	text := strings.TrimSpace(errorText)
	if text == "" || isTransientACPStallError(text) {
		return ""
	}
	switch {
	case modelQuotaRE.MatchString(text):
		return modelErrorQuota
	case modelAuthRE.MatchString(text):
		return modelErrorAuth
	case modelRateRE.MatchString(text):
		return modelErrorRateLimit
	case modelDownRE.MatchString(text):
		return modelErrorUnavailable
	}
	return ""
}

// modelDeadTurn is the kind of model error th's last turn died on, "" when
// the turn finished, or died on something a different model won't fix.
func modelDeadTurn(turn *PiTurn) string {
	if turn == nil || !turn.Failed() || turn.ID == "" {
		return ""
	}
	return classifyModelError(turn.Error)
}

// modelErrorWords says a kind in plain words, for notes and the desk.
func modelErrorWords(kind string) string {
	switch kind {
	case modelErrorQuota:
		return "hit its spend limit"
	case modelErrorRateLimit:
		return "was rate limited"
	case modelErrorUnavailable:
		return "was unavailable"
	case modelErrorAuth:
		return "needs signing in again"
	}
	return "failed"
}

var (
	resetEpochRE    = regexp.MustCompile(`(?i)"resets?_at"\s*:\s*(\d{10,13})`)
	resetISORE      = regexp.MustCompile(`(?i)\bresets?\s+(?:at\s+)?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?)`)
	resetMonthDayRE = regexp.MustCompile(`(?i)\bresets?\s+(?:at\s+|on\s+)?(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\s+(\d{1,2})(?:st|nd|rd|th)?(?:,?\s+(\d{4}))?(?:,?\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)?)?`)
	// A short window names only a clock time: "your 5-hour limit resets
	// 1:40pm (America/Toronto)". That's today at that time, or tomorrow when
	// it has already gone by — the window it belongs to can't be longer.
	resetClockRE   = regexp.MustCompile(`(?i)\bresets?\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)\b`)
	resetClock24RE = regexp.MustCompile(`(?i)\bresets?\s+(?:at\s+)?(\d{1,2}):(\d{2})\b`)
	resetInRE      = regexp.MustCompile(`(?i)\b(?:resets?|retry|try again)\s+(?:in|after)\s+([^\n.;,)]+)`)
	resetPartRE    = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(?:(days?|hours?|hrs?|minutes?|mins?|seconds?|secs?)\b|([dhms]))`)
	retryAfterRE   = regexp.MustCompile(`(?i)retry[- ]?after["']?\s*[:=]\s*"?(\d+(?:\.\d+)?)`)
)

// parseModelResetAt is when a provider says its limit comes back, read from
// the error that killed the turn. It mirrors parseResetAtMs and
// parseResetDurationMs in pi/router.ts — the same words, parsed the same
// way, so the ticker and the router never disagree about when a pool
// returns — plus the clock-only form a five-hour window uses, which the
// router now reads too. Relative forms count from the turn, not from now:
// a worker found hours later shouldn't wait the full window again. The
// zero time means the error named no reset.
func parseModelResetAt(errorText string, turnAt, now time.Time) time.Time {
	if strings.TrimSpace(errorText) == "" {
		return time.Time{}
	}
	loc := now.Location()
	if loc == nil {
		loc = time.Local
	}
	capReset := func(t time.Time) time.Time {
		if limit := now.Add(quotaMaxResetDuration); t.After(limit) {
			return limit
		}
		return t
	}
	if m := resetEpochRE.FindStringSubmatch(errorText); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		var t time.Time
		if len(m[1]) > 10 {
			t = time.UnixMilli(n)
		} else {
			t = time.Unix(n, 0)
		}
		if t.After(turnAt) {
			return capReset(t.UTC())
		}
	}
	if m := resetISORE.FindStringSubmatch(errorText); m != nil {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
			if t, err := time.ParseInLocation(layout, m[1], loc); err == nil {
				if t.After(turnAt) {
					return capReset(t.UTC())
				}
				break
			}
		}
	}
	if m := resetMonthDayRE.FindStringSubmatch(errorText); m != nil {
		months := map[string]time.Month{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
		day, _ := strconv.Atoi(m[2])
		hour, minute := clockParts(m[4], m[5], m[6])
		year := turnAt.In(loc).Year()
		if m[3] != "" {
			year, _ = strconv.Atoi(m[3])
		}
		t := time.Date(year, months[strings.ToLower(m[1])], day, hour, minute, 0, 0, loc)
		if m[3] == "" && !t.After(turnAt) {
			t = time.Date(year+1, months[strings.ToLower(m[1])], day, hour, minute, 0, 0, loc)
		}
		if t.After(turnAt) {
			return capReset(t.UTC())
		}
	}
	if m := resetClockRE.FindStringSubmatch(errorText); m != nil {
		hour, minute := clockParts(m[1], m[2], m[3])
		return capReset(nextClockTime(turnAt, hour, minute, loc))
	}
	if m := resetClock24RE.FindStringSubmatch(errorText); m != nil {
		hour, _ := strconv.Atoi(m[1])
		minute, _ := strconv.Atoi(m[2])
		if hour < 24 && minute < 60 {
			return capReset(nextClockTime(turnAt, hour, minute, loc))
		}
	}
	if d := parseModelResetDuration(errorText); d > 0 {
		return capReset(turnAt.Add(d).UTC())
	}
	if m := retryAfterRE.FindStringSubmatch(errorText); m != nil {
		if secs, err := strconv.ParseFloat(m[1], 64); err == nil && secs > 0 {
			return capReset(turnAt.Add(time.Duration(secs * float64(time.Second))).UTC())
		}
	}
	return time.Time{}
}

func clockParts(hourText, minuteText, ampm string) (int, int) {
	hour, _ := strconv.Atoi(hourText)
	minute, _ := strconv.Atoi(minuteText)
	switch strings.ToLower(ampm) {
	case "pm":
		if hour < 12 {
			hour += 12
		}
	case "am":
		if hour == 12 {
			hour = 0
		}
	}
	return hour, minute
}

// nextClockTime is the next moment at hour:minute local after from. A
// five-hour window resetting at 1:40pm, read at 1:50pm, means tomorrow
// only in the sense that today has gone: the worker died before the reset,
// so from is the turn, and the turn is what makes this exact.
func nextClockTime(from time.Time, hour, minute int, loc *time.Location) time.Time {
	lt := from.In(loc)
	t := time.Date(lt.Year(), lt.Month(), lt.Day(), hour, minute, 0, 0, loc)
	if !t.After(from) {
		t = t.AddDate(0, 0, 1)
	}
	return t.UTC()
}

func parseModelResetDuration(errorText string) time.Duration {
	m := resetInRE.FindStringSubmatch(errorText)
	if m == nil {
		return 0
	}
	units := map[byte]time.Duration{'d': 24 * time.Hour, 'h': time.Hour, 'm': time.Minute, 's': time.Second}
	var total time.Duration
	for _, part := range resetPartRE.FindAllStringSubmatch(m[1], -1) {
		n, err := strconv.ParseFloat(part[1], 64)
		if err != nil || n < 0 {
			continue
		}
		unit := part[2]
		if unit == "" {
			unit = part[3]
		}
		total += time.Duration(n * float64(units[strings.ToLower(unit)[0]]))
	}
	return min(total, quotaMaxResetDuration)
}

// modelPoolOf is the subscription pool a model spends from, which is what
// cooldowns and quota readings key on. It mirrors poolOf in pi/router.ts:
// the ACP bridge serves Claude and Muse under one "acp" provider, so
// keying on the provider would let a Claude spend limit park Muse with it.
func modelPoolOf(ref string) string {
	provider, id, _, ok := parsePiPhysicalModel(ref)
	if !ok {
		provider, id, _ = strings.Cut(ref, "/")
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	switch prov {
	case "":
		return ""
	case "acp":
		lower := strings.ToLower(id)
		switch {
		case strings.HasPrefix(lower, "claude-sub/"):
			return "claude"
		case strings.HasPrefix(lower, "muse"):
			return "meta"
		}
		return "acp"
	case "anthropic":
		return "claude"
	}
	return prov
}

// poolWords names a pool the way a person would.
func poolWords(pool string) string {
	switch pool {
	case "claude":
		return "Claude"
	case "antigravity":
		return "Antigravity"
	case "openai", "openai-codex":
		return "OpenAI"
	case "meta":
		return "Muse"
	case "":
		return "its model"
	}
	return pool
}

// quotaNameForPool is the quota.json key a pool's reading lives under.
func quotaNameForPool(pool string) string {
	if strings.HasPrefix(pool, "openai") {
		return "openai"
	}
	return pool
}

// --- What the dead run actually did -------------------------------------
//
// Pi calls one model request a turn. A limit error arrives at the start of
// a request, so the request itself ran no tools — but the run it belonged
// to may have run hundreds, and the last batch's results are exactly what
// the dead model never got to see. That was true of every real spend-limit
// death on disk when this was built: four workers died on the request right
// after a tool result, and one died on its very first request, before any
// tool ran. Recovery therefore never replays anything. It resumes the same
// session, where those results already live, and it briefs the resuming
// model on what it inherited instead of leaving it to infer that the
// history ends mid-thought.
//
// A tool call with no result is the one genuinely unknown shape. A local
// one (a write, a test) the resuming model can verify from the worktree, so
// it resumes with orders to check before acting. An outward or irreversible
// one (a push, a merge, a deploy, a message) parks for the operator:
// guessing there would either repeat a side effect or silently skip work
// somebody else can see.

type deadTool struct {
	Name    string
	Detail  string // path or short command, never file contents
	Done    bool
	IsError bool
}

type modelDeath struct {
	Turn          PiTurn // cursor is the last terminal entry, error is the model's
	Kind          string
	Selected      string // model the session selected ("quartermaster/worker-auto" or physical)
	RouterModel   string
	Cooldowns     map[string]piRouterCooldownMeta
	ToolsInRun    int
	LastBatch     []deadTool // calls whose results the dead model never saw
	Unknown       []deadTool // calls with no result at all
	UnknownUnsafe []deadTool // unknown and outward/irreversible
	LastText      string     // last thing the dead model said before its last tools
	Checkpoint    *verifiedCheckpoint
	ToolsSince    int // tool calls after the checkpoint: the ambiguous gap
}

// verifiedCheckpoint is a boundary the harness observed itself, where the
// work was shown to hold rather than merely saved: a test or vet run that
// passed, a commit that landed, a review verdict recorded. Nobody has to
// remember to checkpoint in prose, and observing one costs the worker
// nothing — the session already records the call and its result, so
// recovery reads them back at death time. That turns recovery from
// interpreting a whole half-finished run into resuming from a verified
// point and accounting for the small gap after it.
type verifiedCheckpoint struct {
	What     string // "tests passed", "commit landed", ...
	Detail   string // the command
	Evidence string // bounded tail of its result
	At       time.Time
}

var checkpointRes = []struct {
	re   *regexp.Regexp
	what string
}{
	{regexp.MustCompile(`(?i)\b(go test|npm (run )?test|yarn test|pnpm test|pytest|cargo test|make test|just test|bun test|vitest|jest|rspec|mix test|dotnet test)\b`), "tests passed"},
	{regexp.MustCompile(`(?i)\b(go vet|golangci-lint|eslint|ruff|clippy|tsc --noEmit)\b`), "checks passed"},
	{regexp.MustCompile(`(?i)\bgit commit\b`), "commit landed"},
	{regexp.MustCompile(`(?i)\bquartermaster review (verdict|record)\b`), "review verdict recorded"},
	{regexp.MustCompile(`(?i)\bquartermaster (close|task close)\b`), "close verified"},
}

func (d *modelDeath) clean() bool { return d != nil && d.ToolsInRun == 0 && len(d.Unknown) == 0 }

var retryArtifactRE = regexp.MustCompile(`(?i)^no user message found to send to\b`)

type sessionScan struct {
	death       *modelDeath
	routerModel string
	lastTurn    *PiTurn
}

type quotaEntry struct {
	Type       string    `json:"type"`
	ID         string    `json:"id"`
	Timestamp  time.Time `json:"timestamp"`
	CustomType string    `json:"customType"`
	Provider   string    `json:"provider"`
	ModelID    string    `json:"modelId"`
	Data       struct {
		State struct {
			Model     string `json:"model"`
			Why       string `json:"why"`
			Cooldowns map[string]struct {
				Until string `json:"until"`
				Kind  string `json:"kind"`
			} `json:"cooldowns"`
		} `json:"state"`
	} `json:"data"`
	Message struct {
		Role         string `json:"role"`
		Provider     string `json:"provider"`
		Model        string `json:"model"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
		ToolCallID   string `json:"toolCallId"`
		ToolName     string `json:"toolName"`
		IsError      bool   `json:"isError"`
		Content      []struct {
			Type      string         `json:"type"`
			Text      string         `json:"text"`
			Name      string         `json:"name"`
			ID        string         `json:"id"`
			Arguments map[string]any `json:"arguments"`
		} `json:"content"`
	} `json:"message"`
}

func toolDetail(name string, args map[string]any) string {
	for _, k := range []string{"path", "file_path", "command", "cmd", "url", "query", "pattern"} {
		if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
			return oneLine(strings.TrimSpace(v))
		}
	}
	return ""
}

var unsafeToolRE = regexp.MustCompile(`(?i)\b(git\s+(push|commit|merge|rebase|reset\s+--hard|clean\b|branch\s+-[dD])|gh\s+(pr\s+(create|merge|comment|close|edit|review)|issue\s+(create|comment|close)|release|api\b[^|]*(-X|--method)\s*(POST|PUT|PATCH|DELETE))|curl\b[^|]*(-X|--request)\s*(POST|PUT|PATCH|DELETE)|wget\b.*--post|rm\s+-[a-z]*r|kubectl\s+(apply|delete|rollout|scale|patch)|terraform\s+(apply|destroy)|pulumi\s+(up|destroy)|docker\s+push|npm\s+publish|systemctl\s+(restart|stop|disable)|deploy|sendmail|osascript)\b`)

// unsafeUnknownTool reports a call whose repetition could repeat an outward
// or irreversible effect. Unknown MCP tools count: recovery can't tell a
// read from a send by name alone with any honesty, beyond obvious reads.
func unsafeUnknownTool(t deadTool) bool {
	name := strings.ToLower(t.Name)
	switch name {
	case "read", "grep", "glob", "ls", "find", "web_search", "websearch", "web_fetch", "webfetch":
		return false
	case "write", "edit", "multiedit", "notebookedit":
		return false // verifiable in the worktree
	case "bash", "shell", "exec", "codemode":
		return unsafeToolRE.MatchString(t.Detail) || strings.Contains(strings.ToLower(t.Detail), "quartermaster ") && !regexp.MustCompile(`(?i)quartermaster\s+(task\s+show|status|context|coordinator\s+status|review\s+status)`).MatchString(t.Detail)
	}
	if strings.Contains(name, "mcp") || strings.Contains(name, "__") {
		for _, read := range []string{"retrieve", "search", "list", "get", "read", "fetch", "view"} {
			if strings.Contains(name, read) {
				return false
			}
		}
		return true
	}
	return unsafeToolRE.MatchString(t.Detail)
}

// scanPiSessionForDeath reads a session tail once and, when its last run
// died on a model error, accounts for that run. Pi's own quick retry after
// a tool result often dies a second time on "No user message found to send
// to Claude" — the bridge wants a user message and the retry has none — so
// that artifact is skipped back to the real error it masks. Without this,
// the commonest death of all wouldn't classify.
func scanPiSessionForDeath(path string) sessionScan {
	var out sessionScan
	if path == "" {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 4<<20 {
		_, _ = f.Seek(fi.Size()-4<<20, 0)
	}
	var entries []quotaEntry
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && (bytes.Contains(line, []byte(`"message"`)) || bytes.Contains(line, []byte(`model_change`)) || bytes.Contains(line, []byte(`pi.virtual-model-state`))) {
			var e quotaEntry
			if json.Unmarshal(line, &e) == nil && e.Type != "" {
				// Tool result bodies can be huge; only identity matters here.
				if e.Message.Role == "toolResult" {
					for i := range e.Message.Content {
						if txt := e.Message.Content[i].Text; len(txt) > 600 {
							e.Message.Content[i].Text = txt[len(txt)-600:]
						}
					}
				}
				entries = append(entries, e)
			}
		}
		if err != nil {
			break
		}
	}
	return scanQuotaEntries(entries)
}

func scanQuotaEntries(entries []quotaEntry) sessionScan {
	var out sessionScan
	selected, routerModel := "", ""
	cooldowns := map[string]piRouterCooldownMeta{}
	for _, e := range entries {
		switch {
		case e.Type == "model_change" && e.Provider != "":
			selected = e.Provider + "/" + e.ModelID
		case e.Type == "custom" && e.CustomType == "pi.virtual-model-state":
			routerModel = e.Data.State.Model
			cooldowns = map[string]piRouterCooldownMeta{}
			for pool, cd := range e.Data.State.Cooldowns {
				if until, err := time.Parse(time.RFC3339Nano, cd.Until); err == nil {
					cooldowns[pool] = piRouterCooldownMeta{Until: until, Kind: cd.Kind}
				}
			}
		}
	}
	out.routerModel = routerModel
	// Last terminal assistant entry, then step over retry artifacts.
	last, deathAt := -1, -1
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Type != "message" || e.Message.Role != "assistant" {
			continue
		}
		switch e.Message.StopReason {
		case "stop", "length", "error", "aborted":
			if last < 0 {
				last = i
				out.lastTurn = &PiTurn{ID: e.ID, At: e.Timestamp, StopReason: e.Message.StopReason, Error: e.Message.ErrorMessage, Provider: e.Message.Provider, Model: e.Message.Model}
			}
			if retryArtifactRE.MatchString(strings.TrimSpace(e.Message.ErrorMessage)) {
				continue
			}
			deathAt = i
		}
		if deathAt >= 0 {
			break
		}
	}
	if deathAt < 0 {
		return out
	}
	e := entries[deathAt]
	kind := ""
	if e.Message.StopReason == "error" || e.Message.StopReason == "aborted" {
		kind = classifyModelError(e.Message.ErrorMessage)
	}
	if kind == "" {
		return out
	}
	// Nothing substantive may follow the death: a later user message or tool
	// result means somebody already moved the session on.
	for _, later := range entries[deathAt+1:] {
		if later.Type == "message" && (later.Message.Role == "user" || later.Message.Role == "toolResult") {
			return out
		}
	}
	d := &modelDeath{
		Turn:        PiTurn{ID: entries[last].ID, At: e.Timestamp, StopReason: e.Message.StopReason, Error: e.Message.ErrorMessage, Provider: e.Message.Provider, Model: e.Message.Model},
		Kind:        kind,
		Selected:    selected,
		RouterModel: routerModel,
		Cooldowns:   cooldowns,
	}
	// The run: back to the last user message before the death.
	start := 0
	for i := deathAt - 1; i >= 0; i-- {
		if entries[i].Type == "message" && entries[i].Message.Role == "user" {
			start = i + 1
			break
		}
	}
	type call struct {
		tool   deadTool
		at     int
		when   time.Time
		result string
	}
	calls := map[string]*call{}
	var order []*call
	lastBatchAt := -1
	for i := start; i < deathAt; i++ {
		en := entries[i]
		if en.Type != "message" {
			continue
		}
		switch en.Message.Role {
		case "assistant":
			hasCall := false
			for _, c := range en.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					d.LastText = strings.TrimSpace(c.Text)
				}
				if c.Type == "toolCall" {
					hasCall = true
					cl := &call{tool: deadTool{Name: c.Name, Detail: toolDetail(c.Name, c.Arguments)}, at: i, when: en.Timestamp}
					if c.ID != "" {
						calls[c.ID] = cl
					}
					order = append(order, cl)
				}
			}
			if hasCall {
				lastBatchAt = i
			}
		case "toolResult":
			if cl := calls[en.Message.ToolCallID]; cl != nil {
				cl.tool.Done, cl.tool.IsError = true, en.Message.IsError
				for _, c := range en.Message.Content {
					if c.Type == "text" {
						cl.result += c.Text
					}
				}
				if cl.tool.Name == "" {
					cl.tool.Name = en.Message.ToolName
				}
			}
		}
	}
	d.ToolsInRun = len(order)
	d.ToolsSince = len(order)
	for i, cl := range order {
		if !cl.tool.Done || cl.tool.IsError {
			continue
		}
		for _, cp := range checkpointRes {
			if cp.re.MatchString(cl.tool.Detail) {
				d.Checkpoint = &verifiedCheckpoint{What: cp.what, Detail: shortTitle(cl.tool.Detail, 200), Evidence: shortTitle(oneLine(cl.result), 300), At: cl.when}
				d.ToolsSince = len(order) - i - 1
				break
			}
		}
	}
	for _, cl := range order {
		if !cl.tool.Done {
			d.Unknown = append(d.Unknown, cl.tool)
			if unsafeUnknownTool(cl.tool) {
				d.UnknownUnsafe = append(d.UnknownUnsafe, cl.tool)
			}
		} else if cl.at == lastBatchAt {
			d.LastBatch = append(d.LastBatch, cl.tool)
		}
	}
	out.death = d
	return out
}

func deadToolLine(t deadTool) string {
	s := t.Name
	if t.Detail != "" {
		s += " " + shortTitle(t.Detail, 160)
	}
	if t.IsError {
		s += " (it errored; the result is in your history)"
	}
	return s
}

// worktreeAccount is a bounded, read-only look at the tree the resuming
// model inherits. It runs at resume time, not death time, because that's
// the state that matters and other work may have touched the tree since.
var worktreeAccountFn = func(dir string) string {
	if dir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return ""
	}
	var parts []string
	if head, err := gitRun(dir, "log", "-1", "--format=%h %s"); err == nil && strings.TrimSpace(head) != "" {
		parts = append(parts, "HEAD "+oneLine(strings.TrimSpace(head)))
	}
	if st, err := gitRun(dir, "status", "--porcelain"); err == nil {
		lines := strings.Split(strings.TrimSpace(st), "\n")
		if strings.TrimSpace(st) == "" {
			parts = append(parts, "the worktree is clean")
		} else {
			shown := lines[:min(len(lines), 20)]
			s := fmt.Sprintf("%d uncommitted path(s):\n%s", len(lines), strings.Join(shown, "\n"))
			if len(lines) > len(shown) {
				s += fmt.Sprintf("\n(+%d more; run git status)", len(lines)-len(shown))
			}
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// quotaResumePrompt briefs the resuming model. The same session already
// holds the whole history, including tool results the dead model never
// saw; this says plainly where the run stopped and what must be verified
// rather than repeated.
func quotaResumePrompt(d *modelDeath, role, dir string, attempt int, waited string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s: automated, not the user, approves nothing] Your previous run stopped mid-task because %s %s (%s). This is automatic recovery attempt %d%s, in this same session, so your history, worktree and task state are all still here. The model may have changed; nothing else has been approved or decided.\n\n",
		toolName, poolWords(modelPoolOf(d.Turn.ModelRef())), modelErrorWords(d.Kind), shortTitle(oneLine(d.Turn.Error), 180), attempt, waited)
	switch {
	case d.clean():
		b.WriteString("The limit hit before any tool ran in that run, so there's no half-finished work to account for. Pick the request up from the top, but check current state first if time has passed.\n")
	default:
		fmt.Fprintf(&b, "The limit hit at the start of a model request, after %d tool call(s) in that run. No tool was interrupted by the limit itself, and you must not replay the run.\n", d.ToolsInRun)
		if len(d.LastBatch) > 0 {
			b.WriteString("\nThe last tool batch finished, but the dead model never saw its results. Those results are in your history right before the error — read them there, then verify the effects in the worktree before you act on them:\n")
			for _, t := range d.LastBatch {
				b.WriteString("- " + deadToolLine(t) + "\n")
			}
		}
		if len(d.Unknown) > 0 {
			b.WriteString("\nThese calls have no recorded result, so whether they happened is unknown. Don't repeat any of them until you've verified the current state directly (the file, git, or the service in question). If you still can't tell, stop and say so rather than guessing:\n")
			for _, t := range d.Unknown {
				b.WriteString("- " + deadToolLine(t) + "\n")
			}
		}
		if d.LastText != "" {
			fmt.Fprintf(&b, "\nThe last thing the dead model said was: %q\n", shortTitle(oneLine(d.LastText), 300))
		}
		b.WriteString("\nTreat this the way you'd pick up someone else's branch: verify what you inherited, don't rewrite or ignore work that's already there, and never repeat an outward or irreversible action whose outcome you haven't confirmed.\n")
	}
	if d.Checkpoint != nil {
		fmt.Fprintf(&b, "\nLast verified checkpoint: %s — %s", d.Checkpoint.What, d.Checkpoint.Detail)
		if d.Checkpoint.Evidence != "" {
			fmt.Fprintf(&b, " (evidence: %s)", d.Checkpoint.Evidence)
		}
		fmt.Fprintf(&b, ". The work held at that point; only the %d tool call(s) after it need your scrutiny, and they're accounted for above. Re-run that verification before you build on the gap if the gap touched what it covered.\n", d.ToolsSince)
	} else if !d.clean() {
		b.WriteString("\nNo verified checkpoint in that run — no passing tests, checks or commit the harness could see — so treat the run's work as unverified until you've checked it yourself.\n")
	}
	if acct := worktreeAccountFn(dir); acct != "" {
		b.WriteString("\nThe worktree right now:\n" + acct + "\n")
	}
	if role == roleReviewer || strings.Contains(role, "review") {
		b.WriteString("\nYou're resuming a review round, and the round is still open. Nothing was approved, rejected or recorded by the interruption. Re-check the head you're reviewing before any verdict, and don't carry forward a conclusion the dead model never wrote down.\n")
	}
	b.WriteString("\nContinue the task from there.")
	return b.String()
}

// --- Where a resume could go --------------------------------------------

type quotaEnv struct {
	router piRouterConfig
	quota  map[string]*quotaSnapshotProvider
}

func loadQuotaEnv(cfg Config) quotaEnv {
	env := quotaEnv{router: cfg.routerConfig(), quota: map[string]*quotaSnapshotProvider{}}
	if b, err := os.ReadFile(piRouterConfigPath()); err == nil {
		var rc piRouterConfig
		if json.Unmarshal(b, &rc) == nil && (len(rc.WorkerModels) > 0 || rc.Pin != "") {
			env.router = rc
		}
	}
	if b, err := os.ReadFile(piQuotaSnapshotPath()); err == nil {
		var raw map[string]json.RawMessage
		if json.Unmarshal(b, &raw) == nil {
			for _, q := range decodeQuotaProviders(raw) {
				if q.p != nil {
					env.quota[strings.ToLower(q.name)] = q.p
				}
			}
		}
	}
	return env
}

// quotaChainFor is the chain a session may resume on, and whether it's a
// deliberate pin. A physical selected model is a pin — that's how a reviewer
// gets a model of its own — and so is a router pin. Otherwise the seat
// decides: frontier roles keep the worker (or coordinator) chain, routine
// work gets its whole routine chain, which today includes implementers.
func quotaChainFor(env quotaEnv, selected, role, failed string) ([]string, bool) {
	if selected != "" {
		if _, virtual := isPiVirtualModel(selected); !virtual {
			return []string{selected}, true
		}
	}
	rc := env.router
	if rc.Pin != "" {
		return []string{rc.Pin}, true
	}
	coordinator := selected == piCoordinatorVirtualModel || role == piSeatCoordinator
	if selected == "" && failed != "" && len(rc.WorkerModels) == 0 {
		return []string{failed}, true
	}
	if !coordinator && rc.seat(role) == "routine" && len(rc.RoutineModels) > 0 {
		return rc.RoutineModels, false
	}
	if coordinator && len(rc.CoordinatorModels) > 0 {
		return rc.CoordinatorModels, false
	}
	if len(rc.WorkerModels) > 0 {
		return rc.WorkerModels, false
	}
	if failed != "" {
		return []string{failed}, true
	}
	return nil, false
}

func modelBackoff(kind string, attempts int) time.Duration {
	base, cap_ := 15*time.Minute, 6*time.Hour
	switch kind {
	case modelErrorRateLimit:
		base, cap_ = 2*time.Minute, 30*time.Minute
	case modelErrorUnavailable:
		base, cap_ = time.Minute, 30*time.Minute
	case modelErrorAuth:
		return 6 * time.Hour
	}
	d := base
	for i := 0; i < attempts && d < cap_; i++ {
		d *= 2
	}
	return min(d, cap_)
}

func quotaJitter(task, turn, pool string, wait time.Duration) time.Duration {
	if wait <= 0 {
		return 0
	}
	maxJ := min(wait/20, 10*time.Minute)
	if maxJ < 30*time.Second {
		maxJ = min(30*time.Second, wait)
	}
	h := sha256.Sum256([]byte(task + "\x00" + turn + "\x00" + pool))
	return time.Duration(binary.BigEndian.Uint64(h[:8]) % uint64(maxJ+1))
}

type chainVerdict struct {
	Available   string // first model a nudge could land on
	WaitingPool string
	WaitingFor  string // model
	ResetAt     time.Time
	ResumeAt    time.Time // reset plus jitter
	Pinned      bool
	StalePools  []string
}

func quotaProviderFresh(env quotaEnv, q *quotaSnapshotProvider, now time.Time) bool {
	if q == nil || !q.Fresh || q.HeadroomPct == nil || q.At.IsZero() {
		return false
	}
	maxAge := quotaMaxAge
	if env.router.QuotaMaxAgeSecs > 0 {
		maxAge = time.Duration(env.router.QuotaMaxAgeSecs) * time.Second
	}
	return now.Sub(q.At) <= maxAge && q.At.Sub(now) <= 5*time.Minute
}

// evaluateChain merges the session's router cooldowns, a cooldown synthesized
// from the death itself (pinned sessions have no router state, and older
// sessions carry a 15-minute guess where the provider named a day), and
// fresh quota readings. Low isn't exhausted: the router will still try a
// pool with a little headroom, and a real error teaches us more than a
// guess would. A fresh reading at zero with a future reset is exhausted.
func evaluateChain(env quotaEnv, task string, d *modelDeath, role string, attempts int, now time.Time) chainVerdict {
	chain, pinned := quotaChainFor(env, d.Selected, role, d.Turn.ModelRef())
	v := chainVerdict{Pinned: pinned}
	failedPool := modelPoolOf(d.Turn.ModelRef())
	blocked := map[string]time.Time{}
	for pool, cd := range d.Cooldowns {
		if pool == "acp" {
			continue // legacy key would block Claude and Muse together
		}
		if pool == "anthropic" {
			pool = "claude"
		}
		blocked[pool] = cd.Until
	}
	// The death itself.
	staleSeen := map[string]bool{}
	markStale := func(pool string) {
		if pool != "" && !staleSeen[pool] {
			staleSeen[pool] = true
			v.StalePools = append(v.StalePools, pool)
		}
	}
	deathUntil := parseModelResetAt(d.Turn.Error, d.Turn.At, now)
	if deathUntil.IsZero() {
		if q := env.quota[quotaNameForPool(failedPool)]; d.Kind == modelErrorQuota && q != nil {
			if !quotaProviderFresh(env, q, now) {
				markStale(failedPool)
			}
			if q.HeadroomPct != nil && *q.HeadroomPct <= 0 && q.TightResetsAt != nil && q.TightResetsAt.After(now) {
				deathUntil = *q.TightResetsAt
			} else {
				deathUntil = d.Turn.At.Add(modelBackoff(d.Kind, attempts))
			}
		} else {
			deathUntil = d.Turn.At.Add(modelBackoff(d.Kind, attempts))
		}
	}
	if deathUntil.IsZero() {
		deathUntil = d.Turn.At.Add(modelBackoff(d.Kind, attempts))
	}
	if deathUntil.After(blocked[failedPool]) {
		blocked[failedPool] = deathUntil
	}
	for _, ref := range chain {
		pool := modelPoolOf(ref)
		until := blocked[pool]
		if q := env.quota[quotaNameForPool(pool)]; q != nil {
			fresh := quotaProviderFresh(env, q, now)
			if !fresh {
				markStale(pool)
			}
			if q.HeadroomPct != nil {
				switch {
				case *q.HeadroomPct <= 0 && q.TightResetsAt != nil && q.TightResetsAt.After(now):
					if q.TightResetsAt.After(until) {
						until = *q.TightResetsAt
					}
				case fresh && pool != failedPool && *q.HeadroomPct >= env.router.RecoverPct && q.At.After(d.Turn.At):
					until = time.Time{} // a newer reading says it recovered
				}
			}
		}
		if until.IsZero() || !until.After(now) {
			// Jitter rides on the cooldown, so a raw reset that just passed
			// doesn't defeat it. A pool with no cooldown at all (a repaired
			// chain, a cleared pin) resumes at once.
			if !until.IsZero() && now.Before(until.Add(quotaJitter(task, d.Turn.ID, pool, until.Sub(d.Turn.At)))) && until.After(d.Turn.At) {
				// fall through to waiting below
			} else {
				v.Available = piModelBase(ref)
				return v
			}
		}
		resume := until.Add(quotaJitter(task, d.Turn.ID, pool, until.Sub(d.Turn.At)))
		if v.ResumeAt.IsZero() || resume.Before(v.ResumeAt) {
			v.WaitingPool, v.WaitingFor, v.ResetAt, v.ResumeAt = pool, piModelBase(ref), until, resume
		}
	}
	return v
}

// --- Durable episode state ----------------------------------------------

type QuotaResumeSnapshot struct {
	TurnID      string    `json:"turn_id"`
	Kind        string    `json:"kind"`
	FailedModel string    `json:"failed_model,omitempty"`
	Error       string    `json:"error,omitempty"`
	Since       time.Time `json:"since"`
	Attempts    int       `json:"attempts,omitempty"`
	ResumeAt    time.Time `json:"resume_at,omitempty"`
	ResetAt     time.Time `json:"reset_at,omitempty"`
	WaitingPool string    `json:"waiting_pool,omitempty"`
	Pinned      bool      `json:"pinned,omitempty"`
	Capacity    bool      `json:"capacity,omitempty"`
	Surfaced    string    `json:"surfaced,omitempty"` // turn+resume key already in the inbox
	AuthTold    bool      `json:"auth_told,omitempty"`
	Escalated   bool      `json:"escalated,omitempty"`
	Uncertain   string    `json:"uncertain,omitempty"`
	SentAt      time.Time `json:"sent_at,omitempty"` // a nudge went out; takeover unconfirmed
	HoldUntil   time.Time `json:"hold_until,omitempty"`
	Checkpoint  string    `json:"checkpoint,omitempty"`
}

func cloneQuotaResume(s *QuotaResumeSnapshot) *QuotaResumeSnapshot {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func formatResumeWhen(t time.Time, now time.Time) string {
	lt, ln := t.Local(), now.Local()
	if lt.Year() == ln.Year() && lt.YearDay() == ln.YearDay() {
		return lt.Format("15:04")
	}
	return lt.Format("Jan 2 15:04")
}

// quotaWaitLine is the one plain line the sidebar, board and desk share.
func quotaWaitLine(s *QuotaResumeSnapshot, now time.Time) string {
	if s == nil || s.TurnID == "" {
		return ""
	}
	switch {
	case s.Uncertain != "":
		return "needs you: a tool's outcome is unknown"
	case s.Escalated:
		return "needs you: automatic model recovery gave up"
	case !s.SentAt.IsZero():
		return "resuming after a model limit"
	case s.Kind == modelErrorAuth && s.WaitingPool == modelPoolOf(s.FailedModel):
		return "needs you: " + poolWords(s.WaitingPool) + " sign-in expired"
	case s.Capacity:
		return "waiting to resume on " + poolWords(s.WaitingPool)
	case !s.ResumeAt.IsZero():
		line := "waiting for " + poolWords(s.WaitingPool) + " · resumes " + formatResumeWhen(s.ResetAt, now)
		if s.Pinned {
			line += " (pinned)"
		}
		return line
	}
	return "waiting for a model"
}

type quotaGuard struct {
	Held, Headless, Relaunching, LiveAsk, Breaker bool
	Blockers                                      []string
}

// quotaBlockReason is the eligibility boundary. Only an in_progress pi
// worker, ready in its session, whose last run died on a model error may
// resume automatically. Everything the operator or the machinery parked on
// purpose stays parked, and the check runs on every pass, so a task paused
// while it waited for quota isn't revived when the quota returns.
func quotaBlockReason(th Thread, g quotaGuard, now time.Time) string {
	switch {
	case th.Task.Status != StatusInProgress:
		return "task status is " + th.Task.Status
	case len(g.Blockers) > 0:
		return "blocked on " + strings.Join(g.Blockers, ", ")
	case th.Task.DeferUntil != nil && th.Task.DeferUntil.After(now):
		return "deferred"
	case g.Held:
		return "task is on hold"
	case g.Headless:
		return "task is headless-owned"
	case g.Relaunching:
		return "worker is scheduled for relaunch"
	case g.Breaker:
		return "circuit breaker tripped"
	case th.Agent == nil:
		return "no active agent"
	case th.AgentUnknown:
		return "agent unobserved"
	case th.Agent.Status == "blocked" || th.Prompt != nil || g.LiveAsk:
		return "worker is at an approval prompt"
	case !agentReady(th.Agent):
		return "agent is " + th.Agent.Status
	case th.Agent.Session.Agent != "pi" && th.Agent.Kind != "pi":
		return "agent is not pi"
	}
	return ""
}

type quotaPlan struct {
	Next          *QuotaResumeSnapshot
	Prompt        string
	Suppress      bool
	Event         *Event
	Milestone     *desktopMilestone
	Note          string
	JournalAction string
	JournalText   string
}

func quotaEvent(th Thread, turnID, summary string, now time.Time) *Event {
	return &Event{Task: th.Task.ID, Kind: EventQuotaWait, Summary: summary, At: now,
		Clears: &InboxCondition{Kind: eventQuotaWaitCondition, Task: th.Task.ID, Key: turnID}}
}

func quotaMilestone(th Thread, reason, key, summary string) *desktopMilestone {
	return &desktopMilestone{Key: desktopMilestoneKey(reason, th.Task.ID, key), Task: th.Task.ID, Reason: reason, Summary: summary}
}

// planQuotaResume is the pure state machine for one thread and one tick.
// capacity says this pass may send another resume; the caller owns the
// per-tick budget.
func planQuotaResume(cfg QuotaResumeConfig, th Thread, prev *QuotaResumeSnapshot, scan sessionScan, env quotaEnv, role string, g quotaGuard, capacity bool, now time.Time) quotaPlan {
	if !cfg.enabled() {
		return quotaPlan{}
	}
	d := scan.death
	// A nudge went out last pass. Confirm what actually took over before
	// claiming anything: the router, not this planner, made the choice.
	if prev != nil && !prev.SentAt.IsZero() {
		moved := th.Agent != nil && th.Agent.Status == "working"
		if scan.lastTurn != nil && scan.lastTurn.ID != prev.TurnID {
			moved = true
		}
		if d != nil && d.Turn.ID != prev.TurnID {
			moved = true // it resumed, then died again; the episode continues below
		}
		if !moved {
			if now.Sub(prev.SentAt) < quotaResumeLostAfter {
				return quotaPlan{Next: prev, Suppress: true}
			}
			cp := *prev // the prompt was lost; try again within the cap
			cp.SentAt = time.Time{}
			prev = &cp
		} else if d == nil || d.Turn.ID == prev.TurnID {
			model := scan.routerModel
			if scan.lastTurn != nil && scan.lastTurn.ID != prev.TurnID && scan.lastTurn.ModelRef() != "" {
				model = scan.lastTurn.ModelRef()
			}
			note := fmt.Sprintf("auto: resumed in the same session after %s %s", poolWords(modelPoolOf(prev.FailedModel)), modelErrorWords(prev.Kind))
			if model != "" {
				note = fmt.Sprintf("auto: %s took over in the same session after %s %s (%s)", model, poolWords(modelPoolOf(prev.FailedModel)), modelErrorWords(prev.Kind), shortTitle(oneLine(prev.Error), 120))
			}
			return quotaPlan{Note: note, JournalAction: "resumed", JournalText: note}
		}
	}
	if d == nil {
		return quotaPlan{} // healthy, moved on, or an error a model won't fix
	}
	if reason := quotaBlockReason(th, g, now); reason != "" {
		return quotaPlan{}
	}
	next := &QuotaResumeSnapshot{TurnID: d.Turn.ID, Kind: d.Kind, FailedModel: d.Turn.ModelRef(), Error: d.Turn.Error, Since: d.Turn.At}
	if d.Checkpoint != nil {
		next.Checkpoint = d.Checkpoint.What + ": " + d.Checkpoint.Detail
	}
	if prev != nil {
		next.Attempts, next.AuthTold, next.Since = prev.Attempts, prev.AuthTold, prev.Since
		if prev.TurnID == d.Turn.ID {
			next.Surfaced, next.Escalated, next.Uncertain = prev.Surfaced, prev.Escalated, prev.Uncertain
			if !prev.HoldUntil.IsZero() && now.Before(prev.HoldUntil) {
				cp := *prev
				return quotaPlan{Next: &cp, Suppress: true}
			}
		}
	}
	if next.Since.IsZero() {
		next.Since = d.Turn.At
	}
	// An outward action with no recorded outcome parks for a person. This
	// is the one mid-turn shape recovery won't guess at.
	if len(d.UnknownUnsafe) > 0 {
		var lines []string
		for _, t := range d.UnknownUnsafe {
			lines = append(lines, deadToolLine(t))
		}
		next.Uncertain = strings.Join(lines, "; ")
		plan := quotaPlan{Next: next, Suppress: true}
		if next.Surfaced != "uncertain:"+d.Turn.ID {
			next.Surfaced = "uncertain:" + d.Turn.ID
			summary := fmt.Sprintf("%s needs you: %s %s mid-run, and a tool call has no recorded outcome (%s). Automatic recovery won't repeat it or guess; check whether it happened, then prompt the worker yourself.", th.Task.ID, poolWords(modelPoolOf(d.Turn.ModelRef())), modelErrorWords(d.Kind), shortTitle(next.Uncertain, 200))
			plan.Event = quotaEvent(th, d.Turn.ID, summary, now)
			plan.Milestone = quotaMilestone(th, desktopReasonQuotaPark, "uncertain:"+d.Turn.ID, summary)
			plan.Note = "auto: parked for the operator — a tool call's outcome is unknown (" + shortTitle(next.Uncertain, 200) + ")"
			plan.JournalAction, plan.JournalText = "uncertain", summary
		}
		return plan
	}
	if next.Attempts >= cfg.MaxResumes {
		next.Escalated = true
		plan := quotaPlan{Next: next, Suppress: true}
		if next.Surfaced != "exhausted:"+d.Turn.ID {
			next.Surfaced = "exhausted:" + d.Turn.ID
			summary := fmt.Sprintf("%s needs you: %d automatic model recoveries didn't get a healthy turn (%s). The worker is still in its session with everything intact.", th.Task.ID, next.Attempts, shortTitle(oneLine(d.Turn.Error), 160))
			plan.Event = quotaEvent(th, d.Turn.ID, summary, now)
			plan.Milestone = quotaMilestone(th, desktopReasonQuotaPark, "exhausted:"+d.Turn.ID, summary)
			plan.Note, plan.JournalAction, plan.JournalText = "auto: "+summary, "exhausted", summary
		}
		return plan
	}
	v := evaluateChain(env, th.Task.ID, d, role, next.Attempts, now)
	next.Pinned = v.Pinned
	staleNote := ""
	if len(v.StalePools) > 0 {
		staleNote = " (stale quota: " + strings.Join(v.StalePools, ", ") + ")"
	}
	if v.Available != "" {
		next.WaitingPool = modelPoolOf(v.Available)
		if !capacity {
			next.Capacity = true
			return quotaPlan{Next: next, Suppress: true}
		}
		next.Attempts++
		next.SentAt = now
		plan := quotaPlan{Next: next, Suppress: true,
			Prompt:        quotaResumePrompt(d, role, th.Agent.Cwd, next.Attempts, ""),
			JournalAction: "resume",
			JournalText:   fmt.Sprintf("model recovery %d/%d: %s %s, chain can land on %s%s", next.Attempts, cfg.MaxResumes, poolWords(modelPoolOf(d.Turn.ModelRef())), modelErrorWords(d.Kind), v.Available, staleNote)}
		if d.Kind == modelErrorAuth && !next.AuthTold {
			next.AuthTold = true
			summary := fmt.Sprintf("%s needs signing in again (%s). %s carried on without it, but the sign-in won't fix itself.", poolWords(modelPoolOf(d.Turn.ModelRef())), shortTitle(oneLine(d.Turn.Error), 140), th.Task.ID)
			plan.Event = quotaEvent(th, d.Turn.ID, summary, now)
			plan.Milestone = quotaMilestone(th, desktopReasonModelAuth, d.Turn.ID, summary)
		}
		return plan
	}
	next.WaitingPool, next.ResetAt, next.ResumeAt = v.WaitingPool, v.ResetAt, v.ResumeAt
	plan := quotaPlan{Next: next, Suppress: true}
	key := d.Turn.ID + ":" + v.WaitingPool + ":" + v.ResumeAt.UTC().Format(time.RFC3339)
	if next.Surfaced != key {
		next.Surfaced = key
		line := quotaWaitLine(next, now)
		summary := fmt.Sprintf("%s is %s. %s %s (%s); the session and worktree are intact and it resumes by itself.", th.Task.ID, line, poolWords(modelPoolOf(d.Turn.ModelRef())), modelErrorWords(d.Kind), shortTitle(oneLine(d.Turn.Error), 140))
		if d.Kind == modelErrorAuth {
			summary = fmt.Sprintf("%s needs you: %s needs signing in again (%s), and there's no other model this work may use. It re-probes every few hours in case you fix the sign-in.", th.Task.ID, poolWords(modelPoolOf(d.Turn.ModelRef())), shortTitle(oneLine(d.Turn.Error), 140))
		}
		plan.Event = quotaEvent(th, d.Turn.ID, summary+staleNote, now)
		plan.Note = "auto: " + line + " — " + shortTitle(oneLine(d.Turn.Error), 140) + staleNote
		plan.JournalAction, plan.JournalText = "parked", summary+staleNote
		if d.Kind == modelErrorAuth {
			next.AuthTold = true
			plan.Milestone = quotaMilestone(th, desktopReasonModelAuth, key, summary)
		} else if v.ResumeAt.Sub(now) > quotaParkNotifyAfter {
			plan.Milestone = quotaMilestone(th, desktopReasonQuotaPark, key, summary)
		}
	}
	return plan
}

func (t Ticker) applyQuotaResume(th Thread, snap *Snapshot, plan quotaPlan, pendingDelivered bool, now time.Time) bool {
	snap.QuotaResume = plan.Next
	prompted := false
	if plan.Prompt != "" {
		switch {
		case pendingDelivered:
			t.log.Printf("quota resume %s: worker already prompted this tick; watching for the takeover", th.Task.ID)
		default:
			if _, err := promptPiAgent(t.herdr, *th.Agent, plan.Prompt); err != nil {
				t.log.Printf("quota resume %s: nudge failed: %v", th.Task.ID, err)
				if snap.QuotaResume != nil {
					snap.QuotaResume.SentAt = time.Time{}
					snap.QuotaResume.HoldUntil = now.Add(5 * time.Minute)
				}
				plan.JournalAction, plan.JournalText = "resume_failed", fmt.Sprintf("model recovery nudge failed: %v", err)
			} else {
				prompted = true
				snap.ReadySince = time.Time{}
				t.log.Printf("quota resume %s: %s", th.Task.ID, plan.JournalText)
			}
		}
	}
	if plan.Event != nil {
		if err := writeEvent(*plan.Event); err != nil {
			t.log.Printf("inbox: %v", err)
		}
	}
	if plan.JournalAction != "" {
		if err := appendJournal(journalRecord{At: now, Kind: journalQuotaResume, Task: th.Task.ID, Class: -1, Action: plan.JournalAction, Pass: plan.JournalAction == "resume" || plan.JournalAction == "resumed", Text: plan.JournalText}); err != nil {
			t.log.Printf("quota resume journal %s: %v", th.Task.ID, err)
		}
	}
	if plan.Note != "" {
		if err := t.tasks.Note(th.Task.ID, plan.Note); err != nil {
			t.log.Printf("quota resume note %s: %v", th.Task.ID, err)
		}
	}
	return prompted
}

// resumeLaneAfterModelDeath keeps a task coordinator in its own session
// when a model dies under it, instead of closing the lane and handing the
// delegation back cold. It waits in place when the coordinator chain has
// nowhere to go — the lane holds its task lease, so nothing else picks the
// delegation up meanwhile — and re-reads router.json while it waits, so a
// repaired chain revives it early. A supervisor restart ends the wait; the
// delegation is still open then, and the usual recovery notice carries it.
func (s *coordinatorExec) resumeLaneAfterModelDeath(l *execLane) {
	cfg := s.opts.QuotaResume
	if !cfg.enabled() {
		return
	}
	for attempt := 1; attempt <= cfg.MaxResumes; attempt++ {
		select {
		case <-l.proc.done:
			return
		case <-s.stop:
			return
		default:
		}
		scan := scanPiSessionForDeath(l.sessionFile)
		d := scan.death
		if d == nil {
			return
		}
		if del, err := GetDelegation(l.delegation); err != nil || del.Terminal || del.State == DelegationParked {
			return
		}
		if len(d.UnknownUnsafe) > 0 {
			var lines []string
			for _, t := range d.UnknownUnsafe {
				lines = append(lines, deadToolLine(t))
			}
			_, _ = TransitionDelegation(l.delegation, DelegationNeedsTJ, fmt.Sprintf("The task coordinator's model died mid-run and a tool call has no recorded outcome (%s). Automatic recovery won't repeat it or guess; check whether it happened.", shortTitle(strings.Join(lines, "; "), 300)), coordinatorExecActor, time.Now())
			return
		}
		for {
			now := time.Now()
			v := evaluateChain(loadQuotaEnv(Config{}), l.task, d, piSeatCoordinator, attempt-1, now)
			if v.Available != "" {
				s.mu.Lock()
				l.quotaWait = ""
				l.ended, l.endOnce, l.settled = make(chan struct{}), false, false
				l.reqID = fmt.Sprintf("quota-resume-%s-%d", l.delegation, attempt)
				reqID, ended := l.reqID, l.ended
				s.mu.Unlock()
				text := quotaResumePrompt(d, piSeatCoordinator, s.opts.Dir, attempt, "") + "\n\nYou're a task coordinator resuming this delegation in the same lane. Report back with `quartermaster coordinator reply` exactly once, as your brief said, and only for work you've verified."
				if _, err := l.proc.call(reqID, "prompt", map[string]any{"message": text, "streamingBehavior": "followUp"}, rpcCommandTimeout); err != nil {
					s.noteError(reqID, err)
					return
				}
				select {
				case <-ended:
				case <-l.proc.done:
					return
				}
				break
			}
			wait := &QuotaResumeSnapshot{TurnID: d.Turn.ID, Kind: d.Kind, FailedModel: d.Turn.ModelRef(), WaitingPool: v.WaitingPool, ResetAt: v.ResetAt, ResumeAt: v.ResumeAt, Pinned: v.Pinned}
			line := quotaWaitLine(wait, now)
			s.mu.Lock()
			changed := l.quotaWait != line
			l.quotaWait = line
			s.mu.Unlock()
			if changed {
				_, _ = TransitionDelegation(l.delegation, DelegationRunning, "Task coordinator "+line+"; it resumes by itself in the same session.", coordinatorExecActor, now)
			}
			delay := min(max(time.Until(v.ResumeAt), time.Second), time.Minute)
			select {
			case <-time.After(delay):
			case <-l.proc.done:
				return
			case <-s.stop:
				return
			}
			if del, err := GetDelegation(l.delegation); err != nil || del.Terminal || del.State == DelegationParked {
				return
			}
		}
	}
}
