package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Task detail pages (/desk/tasks/<id>, /desk/tasks/<id>.json), live-store
// batch task-ID resolution (POST /desk/tasks/resolve), and human-gated task
// note addition (POST /desk/tasks/<id>/note).
//
// Security invariants:
//   - Every route enforces the exact same Tailnet peer identity, opt-in
//     self-host WebAuthn passkey session, live policy/secret revocation, and
//     worker-host exclusion boundary (requireDeskAuth + recheckLiveTapIdentity)
//     BEFORE validating task IDs or touching the task store.
//   - Strict canonical task-ID validation rejects path traversal, percent-
//     encoded segments, slashes, trailing dots, and reserved names with 404.
//   - HTML pages run under tapDenyFraming and per-request cryptographic nonce
//     CSP (tapInboxMetaCSP) with zero inline style/script/event attributes.
//   - JSON endpoints run under tapDenyFraming + tapDeskAPICSP, Cache-Control:
//     no-store, nosniff, and Referrer-Policy: same-origin.
//   - POST /desk/tasks/resolve and POST /desk/tasks/<id>/note enforce
//     requireSameOriginPost + requireDeskMutationHeaders (X-Quartermaster-Desk:
//     1 + application/json) + strict JSON decoding with bounded payload limits.
//   - POST /desk/tasks/<id>/note additionally enforces a fresh, single-use,
//     session-bound, target-bound WebAuthn passkey assertion on self-host
//     sessions and collapses multiline input under explicit operator provenance
//     so notes can never spoof structured protocol lines.

const (
	tapKindNote                 = "note"
	deskResolvePostMaxBytes     = 16 * 1024
	deskResolveMaxBatch         = 64
	deskNotePostMaxBytes        = 32 * 1024
	deskNoteMaxRunes            = 2000
	deskTaskDetailMaxMilestones = 20
	inboxTaskIndexMaxIDs        = 500
	inboxTaskIndexMaxPrefixes   = 100
)

type tapTaskRecord struct {
	Task               Task
	Design             string
	AcceptanceCriteria string
	StructuredNotes    []store.TaskNote
}

// tapTaskEnv supplies deterministic task detail/resolve/note hooks for tests.
// Production falls back to liveTapInboxEnv and live promptEnv/store hooks.
type tapTaskEnv struct {
	show    func(ctx context.Context, id string) (tapTaskRecord, error)
	listAll func(ctx context.Context) ([]Task, error)
	resolve func(ctx context.Context, ids []string) (map[string]deskResolvedTask, error)
	addNote func(ctx context.Context, id, actor, body string) error
}

type inboxTaskLinkIndex struct {
	KnownIDs []string `json:"known_ids,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
}

type deskResolvedTask struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
	Path   string `json:"path"`
}

type deskTasksResolveRequest struct {
	IDs []string `json:"ids"`
}

type deskTasksResolveResponse struct {
	OK    bool                        `json:"ok"`
	Tasks map[string]deskResolvedTask `json:"tasks"`
}

type deskTaskNoteAssertionOptionsRequest struct {
	Text string `json:"text"`
}

type deskTaskNoteRequest struct {
	Text                string                    `json:"text"`
	WebAuthnChallengeID string                    `json:"webauthn_challenge_id,omitempty"`
	WebAuthnAssertion   *webAuthnAssertionPayload `json:"webauthn_assertion,omitempty"`
}

type deskTaskNoteResponse struct {
	OK      bool   `json:"ok"`
	Task    string `json:"bead"` // compat: phase B (#434)
	Note    string `json:"note"`
	Message string `json:"message"`
}

type deskTaskDetailSnapshot struct {
	Version      int                `json:"version"`
	GeneratedAt  time.Time          `json:"generated_at"`
	Viewer       inboxViewer        `json:"viewer"`
	Task         deskTaskDetail     `json:"task"`
	Relations    deskTaskRelations  `json:"relations"`
	Execution    deskTaskExecution  `json:"execution"`
	ProfileText  string             `json:"profile_text,omitempty"`
	Breaker      string             `json:"breaker,omitempty"`
	Question     *inboxQuestion     `json:"question,omitempty"`
	Prompt       *inboxPrompt       `json:"prompt,omitempty"`
	PendingPlans []inboxPlan        `json:"pending_plans,omitempty"`
	Delegations  []inboxDelegation  `json:"delegations,omitempty"`
	Milestones   []tapMilestoneCard `json:"milestones,omitempty"`
	Notes        []deskTaskNote     `json:"notes"`
	// History is the notes in plain words, routine runs folded (plainnotes.go).
	// Notes stays exactly as stored, for the raw view and for anything reading
	// this as data.
	History      []deskHistoryEntry `json:"history,omitempty"`
	KnownTaskIDs []string           `json:"known_task_ids,omitempty"`
	CanClose     bool               `json:"can_close"`
	CanAddNote   bool               `json:"can_add_note"`
	ActivityBack string             `json:"-"`
	Warnings     []string           `json:"warnings,omitempty"`

	CSPNonce  string       `json:"-"`
	MetaCSP   string       `json:"-"`
	InlineCSS template.CSS `json:"-"`
	InlineJS  template.JS  `json:"-"`
}

type deskTaskDetail struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Status      string    `json:"status"`
	Priority    int       `json:"priority"`
	Type        string    `json:"issue_type,omitempty"`
	Assignee    string    `json:"assignee,omitempty"`
	Labels      []string  `json:"labels,omitempty"`
	LabelWords  []string  `json:"label_words,omitempty"`
	Repo        string    `json:"repo,omitempty"`
	Parent      string    `json:"parent,omitempty"`
	CreatedAt   time.Time `json:"created_at,omitzero"`
	UpdatedAt   time.Time `json:"updated_at,omitzero"`
	ClosedAt    time.Time `json:"closed_at,omitzero"`
	CloseReason string    `json:"close_reason,omitempty"`
	Age         string    `json:"age,omitempty"`
	OpenAge     string    `json:"open_age,omitempty"`
	// Aging is how long the task has gone untouched, in words, and when it
	// expires if it is on notice (backlog.go).
	Aging              string         `json:"aging,omitempty"`
	Description        string         `json:"description,omitempty"`
	Design             string         `json:"design,omitempty"`
	AcceptanceCriteria string         `json:"acceptance_criteria,omitempty"`
	Profile            string         `json:"profile,omitempty"`
	ChildProgress      *ChildProgress `json:"child_progress,omitempty"`
}

type deskTaskRef struct {
	ID       string `json:"id"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
	Priority *int   `json:"priority,omitempty"`
	Type     string `json:"relation_type,omitempty"`
	Exists   bool   `json:"exists"`
	Path     string `json:"path,omitempty"`
}

type deskTaskRelations struct {
	Parent    *deskTaskRef  `json:"parent,omitempty"`
	Parents   []deskTaskRef `json:"parents,omitempty"`
	Children  []deskTaskRef `json:"children,omitempty"`
	BlockedBy []deskTaskRef `json:"blocked_by,omitempty"`
	Blocks    []deskTaskRef `json:"blocks,omitempty"`
	Related   []deskTaskRef `json:"related,omitempty"`
}

type deskTaskExecution struct {
	Group          string                `json:"group,omitempty"`
	Stage          string                `json:"stage,omitempty"`
	StateKind      string                `json:"state_kind,omitempty"`
	Waiting        string                `json:"waiting,omitempty"`
	Gate           string                `json:"gate,omitempty"`
	RollingOut     bool                  `json:"rolling_out,omitempty"`
	Stale          bool                  `json:"stale,omitempty"`
	HasWorker      bool                  `json:"has_worker,omitempty"`
	AgentKind      string                `json:"agent_kind,omitempty"`
	AgentStatus    string                `json:"agent_status,omitempty"`
	AgentHost      string                `json:"agent_host,omitempty"`
	AgentBackend   string                `json:"agent_backend,omitempty"`
	WorkerSummary  string                `json:"worker_summary,omitempty"`
	WorkerProvider string                `json:"worker_provider,omitempty"`
	WorkerModel    string                `json:"worker_model,omitempty"`
	QuotaWait      *inboxWorkerQuotaWait `json:"quota_wait,omitempty"`
	PRs            []deskTaskPR          `json:"prs,omitempty"`
}

type deskTaskPR struct {
	Number         int      `json:"number,omitempty"`
	Name           string   `json:"name,omitempty"`
	Title          string   `json:"title,omitempty"`
	URL            string   `json:"url,omitempty"`
	State          string   `json:"state,omitempty"`
	Draft          bool     `json:"draft,omitempty"`
	HeadSHA        string   `json:"head_sha,omitempty"`
	ShortSHA       string   `json:"short_sha,omitempty"`
	MergeState     string   `json:"merge_state,omitempty"`
	ReviewState    string   `json:"review_state,omitempty"`
	ReviewDecision string   `json:"review_decision,omitempty"`
	AutoMerge      bool     `json:"auto_merge,omitempty"`
	ChecksSummary  string   `json:"checks_summary,omitempty"`
	ChecksPassing  int      `json:"checks_passing,omitempty"`
	ChecksPending  int      `json:"checks_pending,omitempty"`
	ChecksFailing  []string `json:"checks_failing,omitempty"`
	Summary        string   `json:"summary,omitempty"`
}

type deskTaskNote struct {
	Seq       int       `json:"seq"`
	Actor     string    `json:"actor,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	Body      string    `json:"body"`
}

// deskHistoryEntry is one step of a task's history as a person reads it: a
// sentence, when it happened in words, and the detail behind it on request.
type deskHistoryEntry struct {
	Kind    string    `json:"kind"`
	Text    string    `json:"text"`
	Detail  string    `json:"detail,omitempty"`
	Link    string    `json:"link,omitempty"`
	When    string    `json:"when,omitempty"`
	At      time.Time `json:"at,omitzero"`
	Routine bool      `json:"routine,omitempty"`
}

// buildDeskHistory renders the redacted notes, never the stored ones, so the
// plain view can't show something the raw view was careful to hide.
func buildDeskHistory(notes []deskTaskNote, now time.Time, closed bool) []deskHistoryEntry {
	sources := make([]noteSource, 0, len(notes))
	for _, n := range notes {
		sources = append(sources, noteSource{Body: n.Body, At: n.CreatedAt, Actor: n.Actor})
	}
	var out []deskHistoryEntry
	for _, e := range foldRoutine(plainHistoryIn(sources, closed)) {
		out = append(out, deskHistoryEntry{Kind: e.Kind, Text: e.Text, Detail: e.Detail,
			Link: e.Link, When: humanTime(e.At, now), At: e.At, Routine: e.Routine})
	}
	return out
}

// isValidDeskTaskID enforces canonical, path-safe task identifiers for /desk/tasks/*.
func isValidDeskTaskID(raw string) bool {
	if raw == "" || raw != strings.TrimSpace(raw) || len(raw) > 128 {
		return false
	}
	if strings.Contains(raw, "..") || strings.HasSuffix(raw, ".") {
		return false
	}
	if !taskName.MatchString(raw) {
		return false
	}
	switch strings.ToLower(raw) {
	case "global", "-", "*", "resolve":
		return false
	}
	return true
}

func deskTaskPath(id string) string {
	if !isValidDeskTaskID(id) {
		return ""
	}
	return "/desk/tasks/" + id
}

// redactDeskFullText removes secret patterns and signed tap tokens while
// preserving full multiline Markdown formatting for task detail views.
func redactDeskFullText(raw string) string {
	if raw == "" {
		return ""
	}
	s := redactSourceSecrets(raw)
	if strings.Contains(s, "/tap/") {
		return reTapPathSecret.ReplaceAllString(s, "/tap/[REDACTED]")
	}
	return s
}

func redactInboxQuestion(q *inboxQuestion) {
	if q == nil {
		return
	}
	q.Title = redactDeskFullText(q.Title)
	q.Question = redactDeskFullText(q.Question)
	q.Details = redactDeskFullText(q.Details)
	q.RunCommand = redactDeskFullText(q.RunCommand)
	if len(q.Lines) > 0 {
		lines := slices.Clone(q.Lines)
		for i := range lines {
			lines[i] = redactDeskFullText(lines[i])
		}
		q.Lines = lines
	}
	if q.Recommendation != nil {
		rec := *q.Recommendation
		rec.Rationale = redactDeskFullText(rec.Rationale)
		q.Recommendation = &rec
	}
	if len(q.Options) > 0 {
		opts := slices.Clone(q.Options)
		for i := range opts {
			opts[i].Label = redactDeskFullText(opts[i].Label)
			opts[i].Description = redactDeskFullText(opts[i].Description)
		}
		q.Options = opts
	}
}

func normalizeDeskTaskNoteText(raw string) (string, int, string) {
	if !utf8.ValidString(raw) {
		return "", http.StatusBadRequest, "note text must be valid UTF-8"
	}
	for _, r := range raw {
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f {
			return "", http.StatusBadRequest, "note text contains invalid control characters"
		}
	}
	normalized := strings.Join(strings.Fields(raw), " ")
	if normalized == "" {
		return "", http.StatusBadRequest, "note text is required"
	}
	if utf8.RuneCountInString(normalized) > deskNoteMaxRunes {
		return "", http.StatusBadRequest, fmt.Sprintf("note text exceeds %d characters", deskNoteMaxRunes)
	}
	return normalized, 0, ""
}

func taskIDPrefix(id string) string {
	base := id
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	dash := strings.LastIndexByte(base, '-')
	if dash <= 0 {
		return ""
	}
	return base[:dash]
}

// buildInboxTaskLinkIndex constructs the bounded known-task index exposed in
// /desk bootstrap and /desk.json so active and recent tasks linkify with zero
// extra round trips while older or newly created tasks resolve via
// POST /desk/tasks/resolve.
func buildInboxTaskLinkIndex(nonClosed, closed []Task, dlgs []inboxDelegation) *inboxTaskLinkIndex {
	seenIDs := make(map[string]bool)
	seenPrefixes := make(map[string]bool)
	var ids []string

	recordPrefix := func(id string) {
		if p := taskIDPrefix(id); p != "" && !seenPrefixes[p] && len(seenPrefixes) < inboxTaskIndexMaxPrefixes {
			seenPrefixes[p] = true
		}
	}
	addID := func(id string) {
		if !isValidDeskTaskID(id) {
			return
		}
		recordPrefix(id)
		if seenIDs[id] || len(ids) >= inboxTaskIndexMaxIDs {
			return
		}
		seenIDs[id] = true
		ids = append(ids, id)
	}

	for _, b := range nonClosed {
		addID(b.ID)
	}
	for _, d := range dlgs {
		addID(d.Task)
		for _, bid := range d.Tasks {
			addID(bid)
		}
	}
	if len(closed) > 0 {
		if len(ids) >= inboxTaskIndexMaxIDs {
			for _, b := range closed {
				if len(seenPrefixes) >= inboxTaskIndexMaxPrefixes {
					break
				}
				if isValidDeskTaskID(b.ID) {
					recordPrefix(b.ID)
				}
			}
		} else {
			orderedClosed := slices.Clone(closed)
			sort.SliceStable(orderedClosed, func(i, j int) bool {
				ti := effectiveTaskTime(orderedClosed[i])
				tj := effectiveTaskTime(orderedClosed[j])
				if !ti.Equal(tj) {
					return ti.After(tj)
				}
				return orderedClosed[i].ID < orderedClosed[j].ID
			})
			for _, b := range orderedClosed {
				addID(b.ID)
			}
		}
	}

	if len(ids) == 0 && len(seenPrefixes) == 0 {
		return nil
	}
	prefixes := make([]string, 0, len(seenPrefixes))
	for p := range seenPrefixes {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	return &inboxTaskLinkIndex{
		KnownIDs: ids,
		Prefixes: prefixes,
	}
}

func liveShowTaskRecord(ctx context.Context, cfg Config, id string) (tapTaskRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if rt, pg, err := openRuntimePG(ctx); pg || err != nil {
		if err != nil {
			return tapTaskRecord{}, err
		}
		t, terr := rt.tasks.Get(ctx, id)
		if terr != nil {
			if errors.Is(terr, store.ErrTaskNotFound) {
				return tapTaskRecord{}, fmt.Errorf("%w: %s", errTaskNotFound, id)
			}
			return tapTaskRecord{}, terr
		}
		notes, _ := rt.tasks.ListNotes(ctx, id)
		return tapTaskRecord{
			Task:               taskFromStore(t),
			Design:             t.Design,
			AcceptanceCriteria: t.AcceptanceCriteria,
			StructuredNotes:    notes,
		}, nil
	}
	b, err := cfg.readTasks().Show(id)
	if err != nil {
		return tapTaskRecord{}, err
	}
	return tapTaskRecord{Task: b}, nil
}

func liveResolveTasks(ctx context.Context, cfg Config, ids []string) (map[string]deskResolvedTask, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out := make(map[string]deskResolvedTask, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if rt, pg, err := openRuntimePG(ctx); pg || err != nil {
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			t, terr := rt.tasks.Get(ctx, id)
			if terr != nil {
				if errors.Is(terr, store.ErrTaskNotFound) {
					continue
				}
				return nil, terr
			}
			out[t.ID] = deskResolvedTask{
				ID:     t.ID,
				Title:  sanitizeDeskSnippet(t.Title, 160),
				Status: t.Status,
				Path:   deskTaskPath(t.ID),
			}
		}
		return out, nil
	}
	bd := cfg.readTasks()
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	matchList := func(tasks []Task) {
		for _, b := range tasks {
			if want[b.ID] {
				out[b.ID] = deskResolvedTask{
					ID:     b.ID,
					Title:  sanitizeDeskSnippet(b.Title, 160),
					Status: b.Status,
					Path:   deskTaskPath(b.ID),
				}
				delete(want, b.ID)
			}
		}
	}
	if nc, err := bd.NonClosed(); err == nil {
		matchList(nc)
	}
	if len(want) > 0 {
		if cl, err := bd.list("--status", StatusClosed, "--brief"); err == nil {
			matchList(cl)
		}
	}
	return out, nil
}

func liveAddTaskNote(ctx context.Context, cfg Config, id, actor, body string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if rt, pg, err := openRuntimePG(ctx); pg || err != nil {
		if err != nil {
			return err
		}
		_, terr := rt.tasks.AddNote(ctx, id, actor, body)
		return terr
	}
	return Tasks{actor: actor, dir: cfg.tasksDir()}.Note(id, body)
}

func isTaskNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errTaskNotFound) || errors.Is(err, store.ErrTaskNotFound) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "not found") || strings.Contains(low, "no issues found")
}

func (s *tapServer) loadTaskRecord(ctx context.Context, id string) (tapTaskRecord, bool, error) {
	if s.deskTasks != nil && s.deskTasks.show != nil {
		rec, err := s.deskTasks.show(ctx, id)
		if err != nil {
			if isTaskNotFoundError(err) {
				return tapTaskRecord{}, false, nil
			}
			return tapTaskRecord{}, false, err
		}
		return rec, true, nil
	}
	if s.inbox != nil && s.inbox.showTask != nil {
		rec, err := s.inbox.showTask(ctx, id)
		if err != nil {
			if isTaskNotFoundError(err) {
				return tapTaskRecord{}, false, nil
			}
			return tapTaskRecord{}, false, err
		}
		return rec, true, nil
	}
	if s.env.show != nil {
		b, err := s.env.show(id)
		if err == nil {
			return tapTaskRecord{Task: b}, true, nil
		}
		if !isTaskNotFoundError(err) {
			return tapTaskRecord{}, false, err
		}
		// Fall through to check inbox fixture lists if present in tests.
	}
	if s.inbox != nil {
		all, err := s.loadAllTasks(ctx)
		if err != nil {
			return tapTaskRecord{}, false, err
		}
		for _, b := range all {
			if b.ID == id {
				return tapTaskRecord{Task: b}, true, nil
			}
		}
		return tapTaskRecord{}, false, nil
	}
	rec, err := liveShowTaskRecord(ctx, s.fullCfg, id)
	if err != nil {
		if isTaskNotFoundError(err) {
			return tapTaskRecord{}, false, nil
		}
		return tapTaskRecord{}, false, err
	}
	return rec, true, nil
}

func (s *tapServer) loadAllTasks(ctx context.Context) ([]Task, error) {
	if s.deskTasks != nil && s.deskTasks.listAll != nil {
		return s.deskTasks.listAll(ctx)
	}
	if s.inbox == nil {
		return nil, nil
	}
	var sets [][]Task
	var firstErr error
	if s.inbox.nonClosed != nil {
		if nc, err := s.inbox.nonClosed(); err == nil {
			sets = append(sets, nc)
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if s.inbox.active != nil && (!s.inbox.deriveActiveFromNonClosed || len(sets) == 0) {
		if act, err := s.inbox.active(); err == nil {
			sets = append(sets, act)
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if s.inbox.closed != nil {
		if cl, err := s.inbox.closed(); err == nil {
			sets = append(sets, cl)
		}
	}
	if len(sets) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return dedupeTasks(sets...), nil
}

func (s *tapServer) resolveTaskBatch(ctx context.Context, ids []string) (map[string]deskResolvedTask, error) {
	out := make(map[string]deskResolvedTask, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if s.deskTasks != nil && s.deskTasks.resolve != nil {
		return s.deskTasks.resolve(ctx, ids)
	}
	if s.inbox != nil && s.inbox.resolveTasks != nil && s.deskTasks == nil {
		return s.inbox.resolveTasks(ctx, ids)
	}

	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	if all, err := s.loadAllTasks(ctx); err == nil {
		for _, b := range all {
			if want[b.ID] {
				out[b.ID] = deskResolvedTask{
					ID:     b.ID,
					Title:  sanitizeDeskSnippet(b.Title, 160),
					Status: b.Status,
					Path:   deskTaskPath(b.ID),
				}
				delete(want, b.ID)
			}
		}
	}
	if len(want) > 0 {
		for id := range want {
			rec, found, err := s.loadTaskRecord(ctx, id)
			if err != nil || !found {
				continue
			}
			out[rec.Task.ID] = deskResolvedTask{
				ID:     rec.Task.ID,
				Title:  sanitizeDeskSnippet(rec.Task.Title, 160),
				Status: rec.Task.Status,
				Path:   deskTaskPath(rec.Task.ID),
			}
		}
	}
	return out, nil
}

func (s *tapServer) writeDeskTaskNote(ctx context.Context, id, actor, body string) error {
	if s.deskTasks != nil && s.deskTasks.addNote != nil {
		return s.deskTasks.addNote(ctx, id, actor, body)
	}
	if s.inbox != nil && s.inbox.addTaskNote != nil {
		return s.inbox.addTaskNote(ctx, id, actor, body)
	}
	if s.env.note != nil {
		return s.env.note(id, body)
	}
	if s.deskClose != nil && s.deskClose.env.note != nil {
		return s.deskClose.env.note(id, body)
	}
	if s.inbox != nil {
		return errors.New("task note writer is not configured")
	}
	return liveAddTaskNote(ctx, s.fullCfg, id, actor, body)
}

func makeDeskTaskRef(id, relType string, byID map[string]Task) deskTaskRef {
	ref := deskTaskRef{
		ID:   id,
		Type: relType,
		Path: deskTaskPath(id),
	}
	if b, ok := byID[id]; ok {
		ref.Exists = true
		ref.Title = sanitizeDeskSnippet(b.Title, 180)
		ref.Status = b.Status
		p := b.Priority
		ref.Priority = &p
	}
	return ref
}

func buildDeskTaskRelations(b Task, allTasks []Task) (deskTaskRelations, *ChildProgress) {
	byID := make(map[string]Task, len(allTasks)+1)
	for _, x := range allTasks {
		if x.ID != "" {
			byID[x.ID] = x
		}
	}
	byID[b.ID] = b

	var rel deskTaskRelations

	parentIDs := b.parentIDs()
	for i, pid := range parentIDs {
		if pid == "" || pid == b.ID {
			continue
		}
		ref := makeDeskTaskRef(pid, store.DepParentChild, byID)
		if i == 0 {
			cp := ref
			rel.Parent = &cp
		}
		rel.Parents = append(rel.Parents, ref)
	}
	if len(rel.Parents) <= 1 {
		rel.Parents = nil
	}

	seenBlockedBy := map[string]bool{}
	seenRelated := map[string]bool{}
	for _, dep := range nonEmptyDeps(b.Dependencies) {
		if dep.DependsOn == "" || dep.DependsOn == b.ID {
			continue
		}
		switch dep.Type {
		case "", store.DepBlocks:
			if !seenBlockedBy[dep.DependsOn] {
				seenBlockedBy[dep.DependsOn] = true
				rel.BlockedBy = append(rel.BlockedBy, makeDeskTaskRef(dep.DependsOn, store.DepBlocks, byID))
			}
		case store.DepParentChild:
			// Already captured in Parent / Parents.
		default:
			if !seenRelated[dep.DependsOn] {
				seenRelated[dep.DependsOn] = true
				rel.Related = append(rel.Related, makeDeskTaskRef(dep.DependsOn, dep.Type, byID))
			}
		}
	}

	seenChildren := map[string]bool{}
	seenBlocks := map[string]bool{}
	var openChildren, closedChildren int
	for _, other := range allTasks {
		if other.ID == "" || other.ID == b.ID {
			continue
		}
		if slices.Contains(other.parentIDs(), b.ID) && !seenChildren[other.ID] {
			seenChildren[other.ID] = true
			rel.Children = append(rel.Children, makeDeskTaskRef(other.ID, store.DepParentChild, byID))
			if other.Status == StatusClosed {
				closedChildren++
			} else {
				openChildren++
			}
		}
		for _, dep := range other.Dependencies {
			if dep.DependsOn == b.ID && (dep.Type == "" || dep.Type == store.DepBlocks) && !seenBlocks[other.ID] {
				seenBlocks[other.ID] = true
				rel.Blocks = append(rel.Blocks, makeDeskTaskRef(other.ID, store.DepBlocks, byID))
			}
		}
	}

	sortRefs := func(refs []deskTaskRef) {
		sort.SliceStable(refs, func(i, j int) bool {
			ci := refs[i].Status == StatusClosed
			cj := refs[j].Status == StatusClosed
			if ci != cj {
				return !ci
			}
			pi, pj := 99, 99
			if refs[i].Priority != nil {
				pi = normalizePriority(*refs[i].Priority)
			}
			if refs[j].Priority != nil {
				pj = normalizePriority(*refs[j].Priority)
			}
			if pi != pj {
				return pi < pj
			}
			return refs[i].ID < refs[j].ID
		})
	}
	sortRefs(rel.Children)
	sortRefs(rel.BlockedBy)
	sortRefs(rel.Blocks)
	sortRefs(rel.Related)

	var prog *ChildProgress
	if total := openChildren + closedChildren; total > 0 {
		pct := (closedChildren * 100) / total
		bucket := ((pct + 5) / 10) * 10
		if bucket > 100 {
			bucket = 100
		}
		prog = &ChildProgress{
			Done:        closedChildren,
			Total:       total,
			Open:        openChildren,
			Percent:     pct,
			WidthBucket: bucket,
			Label:       fmt.Sprintf("%d/%d", closedChildren, total),
		}
	}
	return rel, prog
}

func buildDeskTaskPRs(th Thread, st TickerState) []deskTaskPR {
	rawPRs := linkedPRs(st, th.Task)
	seen := map[string]bool{}
	var ordered []PR
	add := func(pr PR) {
		key := pr.URL
		if key == "" && pr.Number > 0 {
			key = fmt.Sprintf("#%d", pr.Number)
		}
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		ordered = append(ordered, pr)
	}
	if th.PR != nil {
		add(*th.PR)
	}
	for _, pr := range rawPRs {
		add(pr)
	}
	for _, pr := range th.Merged {
		add(pr)
	}
	if len(ordered) == 0 {
		return nil
	}
	out := make([]deskTaskPR, 0, len(ordered))
	for _, pr := range ordered {
		checks := summarizeChecks(pr.Checks)
		if th.PR != nil && ((pr.URL != "" && pr.URL == th.PR.URL) || (pr.Number > 0 && pr.Number == th.PR.Number)) {
			checks = th.Checks
		}
		var failing []string
		if len(checks.Failing) > 0 {
			limit := min(inboxRowMaxFailingChecks, len(checks.Failing))
			failing = make([]string, 0, limit)
			for _, f := range checks.Failing[:limit] {
				if clean := sanitizeDeskSnippet(f, 80); clean != "" {
					failing = append(failing, clean)
				}
			}
		}
		safeURL := ""
		if isSafeHTTPURL(pr.URL) {
			safeURL = pr.URL
		}
		shortSHA := pr.HeadSHA
		if len(shortSHA) > 10 {
			shortSHA = shortSHA[:10]
		}
		item := deskTaskPR{
			Number:         pr.Number,
			Name:           sanitizeDeskSnippet(prName(pr), 96),
			Title:          sanitizeDeskSnippet(pr.Title, 180),
			URL:            safeURL,
			State:          strings.ToLower(strings.TrimSpace(pr.State)),
			Draft:          pr.IsDraft,
			HeadSHA:        pr.HeadSHA,
			ShortSHA:       shortSHA,
			MergeState:     strings.ToLower(strings.TrimSpace(pr.MergeState)),
			ReviewState:    approval(&pr),
			ReviewDecision: strings.ToLower(strings.ReplaceAll(strings.TrimSpace(pr.ReviewDecision), "_", " ")),
			AutoMerge:      pr.AutoMerge != nil,
			ChecksSummary:  sanitizeDeskSnippet(checkSummary(checks), inboxRowSummaryMaxRunes),
			ChecksPassing:  checks.Passing,
			ChecksPending:  checks.Pending,
			ChecksFailing:  failing,
			Summary:        sanitizeDeskSnippet(prSummaryWithChecks(pr, checks), inboxRowSummaryMaxRunes),
		}
		out = append(out, item)
	}
	return out
}

func buildDeskTaskNotes(rec tapTaskRecord) []deskTaskNote {
	if len(rec.StructuredNotes) > 0 {
		ordered := slices.Clone(rec.StructuredNotes)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].Seq != ordered[j].Seq {
				return ordered[i].Seq < ordered[j].Seq
			}
			return ordered[i].ID < ordered[j].ID
		})
		out := make([]deskTaskNote, 0, len(ordered))
		for _, n := range ordered {
			body := redactDeskFullText(strings.TrimSpace(n.Body))
			if body == "" {
				continue
			}
			out = append(out, deskTaskNote{
				Seq:       n.Seq,
				Actor:     sanitizeDeskSnippet(n.Actor, 64),
				CreatedAt: n.CreatedAt,
				Body:      body,
			})
		}
		return out
	}
	lines := noteLines(rec.Task.Notes)
	out := make([]deskTaskNote, 0, len(lines))
	for i, line := range lines {
		body := redactDeskFullText(line)
		if body == "" {
			continue
		}
		out = append(out, deskTaskNote{
			Seq:  i + 1,
			Body: body,
		})
	}
	return out
}

func (s *tapServer) buildTaskDetailSnapshot(ctx context.Context, ident tapIdentity, id string, now time.Time) (deskTaskDetailSnapshot, bool, error) {
	rec, found, err := s.loadTaskRecord(ctx, id)
	if err != nil {
		return deskTaskDetailSnapshot{}, false, err
	}
	if !found {
		return deskTaskDetailSnapshot{}, false, nil
	}
	b := rec.Task

	allTasks, _ := s.loadAllTasks(ctx)
	relations, childProg := buildDeskTaskRelations(b, allTasks)

	var st TickerState
	var snoozes SnoozeState
	byName := map[string]Agent{}
	var warnings []string

	if s.inbox != nil {
		if s.inbox.loadState != nil {
			st = s.inbox.loadState()
		}
		if s.inbox.loadSnooze != nil {
			snoozes = s.inbox.loadSnooze()
		} else {
			snoozes = loadSnoozeState()
		}
		if s.inbox.agents != nil {
			agents, aerr := s.inbox.agents()
			if aerr != nil {
				warnings = append(warnings, "agent list unavailable: "+aerr.Error())
			} else {
				for _, a := range agents {
					if a.Name != "" {
						byName[a.Name] = a
					}
				}
			}
		}
	} else {
		snoozes = loadSnoozeState()
	}
	if _, ok := byName[agentName(b.ID)]; !ok && s.env.agent != nil {
		host := taskHost(b)
		if host == "" {
			host = localHost
		}
		if a, aerr := s.env.agent(host, agentName(b.ID)); aerr == nil && a != nil {
			byName[agentName(b.ID)] = *a
		}
	}

	th := threadForAtRaw(s.fullCfg, st, b, byName, now)
	if childProg != nil && childProg.Open > 0 {
		th.OpenChildren = childProg.Open
		th = th.derive()
	}

	activeByID := map[string]Task{b.ID: b}
	allPlans := s.collectPendingPlans(activeByID, now)
	var taskPlans []inboxPlan
	pendingPlans := map[string]string{}
	for _, pl := range allPlans {
		if pl.Task == b.ID {
			taskPlans = append(taskPlans, pl)
		}
		pendingPlans[pl.Digest] = pl.ApprovePath
		pendingPlans[pl.ShortDigest] = pl.ApprovePath
	}

	deskEvs, _ := readDeskEvents()

	runtimeFn := inspectWorkerRuntime
	if s.inbox != nil && s.inbox.workerRuntime != nil {
		runtimeFn = s.inbox.workerRuntime
	}
	rowDetails := buildInboxRowDetailsWithRuntime(th, runtimeFn(th, st.Threads[b.ID], now))

	var promptItem *inboxPrompt
	if th.Agent != nil && th.Agent.Status == "blocked" {
		if p := s.readLivePrompt(b, th.Agent); p != nil {
			if item, ok := s.buildPromptItem(th, *p, now); ok {
				promptItem = &item
			}
		}
	}

	var questionItem *inboxQuestion
	if b.Status == StatusNeedsMe && !answered(th) {
		q := s.buildQuestionItem(th, pendingPlans, now)
		if parked, kind, until := classifyNeedsYou(s.fullCfg, th, snoozes, now); parked {
			q.Parked = true
			q.parkedKind = kind
			q.ParkedReason = formatParkedReason(kind, until, b.UpdatedAt, now)
			if !until.IsZero() {
				u := until
				q.SnoozedUntil = &u
			}
		}
		redactInboxQuestion(&q)
		questionItem = &q
	}

	var taskDlgs []inboxDelegation
	if dlgs, _, _, _, derr := s.collectInboxDelegations(deskEvs); derr == nil {
		for _, d := range dlgs {
			if d.Task == b.ID || slices.Contains(d.Tasks, b.ID) {
				taskDlgs = append(taskDlgs, d)
			}
		}
	}

	rawMilestones := loadMilestones(b.ID, deskTaskDetailMaxMilestones)
	milestones := make([]tapMilestoneCard, 0, len(rawMilestones))
	for _, m := range rawMilestones {
		summary := sanitizeDeskSnippet(m.Summary, 300)
		phase := sanitizeDeskSnippet(m.Phase, 40)
		if summary == "" && phase == "" {
			continue
		}
		milestones = append(milestones, tapMilestoneCard{
			Version: m.Version,
			At:      sanitizeDeskSnippet(m.At, 40),
			Task:    b.ID,
			Phase:   phase,
			Status:  sanitizeDeskSnippet(m.Status, 24),
			Summary: summary,
		})
	}

	ages := computeTaskAges(b, now)
	ds := th.derived()
	grp := ds.group()
	stage := ""
	if b.Status == StatusInProgress {
		stage = lifecycleStage(th)
	}

	execState := deskTaskExecution{
		Group:          sectionName(grp),
		Stage:          stage,
		StateKind:      string(ds.Kind),
		Waiting:        string(ds.Waiting),
		Gate:           string(ds.Gate),
		RollingOut:     ds.RollingOut,
		Stale:          ds.stale(now),
		HasWorker:      th.Agent != nil,
		WorkerSummary:  rowDetails.WorkerSummary,
		WorkerProvider: rowDetails.WorkerProvider,
		WorkerModel:    rowDetails.WorkerModel,
		QuotaWait:      rowDetails.QuotaWait,
		PRs:            buildDeskTaskPRs(th, st),
	}
	if th.Agent != nil {
		execState.AgentKind = th.Agent.Kind
		execState.AgentStatus = th.Agent.Status
		execState.AgentHost = th.Agent.Host
		execState.AgentBackend = th.Agent.Backend
	}

	// Build bounded known task IDs for zero-latency linkification inside
	// description, design, acceptance criteria, and notes.
	knownSet := map[string]bool{}
	var knownIDs []string
	addKnown := func(kid string) {
		if !isValidDeskTaskID(kid) || knownSet[kid] || len(knownIDs) >= inboxTaskIndexMaxIDs {
			return
		}
		knownSet[kid] = true
		knownIDs = append(knownIDs, kid)
	}
	addKnown(b.ID)
	if relations.Parent != nil {
		addKnown(relations.Parent.ID)
	}
	for _, r := range relations.Parents {
		addKnown(r.ID)
	}
	for _, r := range relations.Children {
		addKnown(r.ID)
	}
	for _, r := range relations.BlockedBy {
		addKnown(r.ID)
	}
	for _, r := range relations.Blocks {
		addKnown(r.ID)
	}
	for _, r := range relations.Related {
		addKnown(r.ID)
	}
	for _, d := range taskDlgs {
		addKnown(d.Task)
		for _, bid := range d.Tasks {
			addKnown(bid)
		}
	}
	for _, other := range allTasks {
		addKnown(other.ID)
	}

	parentID := ""
	if relations.Parent != nil {
		parentID = relations.Parent.ID
	}

	_, profileText := s.fullCfg.taskProfile(b)
	breakerReason := ""
	if br, tripped := breakerFor(b.ID); tripped {
		breakerReason = br.Reason
	}
	notes := buildDeskTaskNotes(rec)
	snap := deskTaskDetailSnapshot{
		Version:     1,
		GeneratedAt: now,
		Viewer: inboxViewer{
			As:           s.fullCfg.operatorName(),
			Device:       ident.Device,
			User:         ident.User,
			SelfHost:     ident.SelfHost,
			PasskeyLabel: ident.PasskeyLabel,
		},
		Task: deskTaskDetail{
			ID:                 b.ID,
			Title:              redactDeskFullText(b.Title),
			Status:             b.Status,
			Priority:           b.Priority,
			Type:               b.Type,
			Assignee:           redactDeskFullText(b.Assignee),
			Labels:             slices.Clone(b.Labels),
			LabelWords:         labelWords(b.Labels),
			Repo:               rowDetails.Repo,
			Parent:             parentID,
			CreatedAt:          b.CreatedAt,
			UpdatedAt:          b.UpdatedAt,
			ClosedAt:           b.ClosedAt,
			CloseReason:        redactDeskFullText(strings.TrimSpace(b.CloseReason)),
			Age:                ages.Waiting,
			OpenAge:            ages.Open,
			Aging:              taskAging(b, loadBacklogNotices(), now),
			Description:        redactDeskFullText(strings.TrimSpace(b.Description)),
			Design:             redactDeskFullText(strings.TrimSpace(rec.Design)),
			AcceptanceCriteria: redactDeskFullText(strings.TrimSpace(rec.AcceptanceCriteria)),
			Profile:            th.Profile,
			ChildProgress:      childProg,
		},
		Relations:    relations,
		Execution:    execState,
		ProfileText:  profileText,
		Breaker:      breakerReason,
		Question:     questionItem,
		Prompt:       promptItem,
		PendingPlans: taskPlans,
		Delegations:  taskDlgs,
		Milestones:   milestones,
		Notes:        notes,
		History:      buildDeskHistory(notes, now, b.Status == StatusClosed),
		KnownTaskIDs: knownIDs,
		CanClose:     b.Status != StatusClosed && b.ID != layer2Target && isValidDeskMutationTaskID(b.ID),
		CanAddNote:   b.ID != layer2Target && isValidDeskTaskID(b.ID),
		Warnings:     warnings,
	}
	return snap, true, nil
}

// handleDeskTasks dispatches /desk/tasks, /desk/tasks/<id>, /desk/tasks/<id>.json,
// /desk/tasks/<id>/note, and /desk/tasks/<id>/note/assertion/options under the
// exact same auth, WebAuthn, framing, and CSP boundary as /desk.
func (s *tapServer) handleDeskTasks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)

	escaped := r.URL.EscapedPath()
	if escaped == "/desk/tasks" || escaped == "/desk/tasks/" {
		if _, ok := s.requireDeskAuth(w, r, false); !ok {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			s.refuse(w, http.StatusMethodNotAllowed, "", "task pages are read-only (GET only)")
			return
		}
		s.renderDeskTaskNotFoundHTML(w, r)
		return
	}

	rest, hasPrefix := strings.CutPrefix(escaped, "/desk/tasks/")
	if !hasPrefix || rest == "" {
		if _, ok := s.requireDeskAuth(w, r, false); !ok {
			return
		}
		s.renderDeskTaskNotFoundHTML(w, r)
		return
	}

	if id, ok := strings.CutSuffix(rest, "/note/assertion/options"); ok && !strings.Contains(id, "/") {
		w.Header().Set("Content-Security-Policy", tapDeskAPICSP)
		s.handleDeskTaskNoteAssertionOptions(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(rest, "/note"); ok && !strings.Contains(id, "/") {
		w.Header().Set("Content-Security-Policy", tapDeskAPICSP)
		s.handleDeskTaskNote(w, r, id)
		return
	}
	if !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".json") {
		w.Header().Set("Content-Security-Policy", tapDeskAPICSP)
		id := strings.TrimSuffix(rest, ".json")
		s.handleDeskTaskJSON(w, r, id)
		return
	}
	if !strings.Contains(rest, "/") {
		s.handleDeskTaskHTML(w, r, rest)
		return
	}

	isJSON := strings.HasSuffix(strings.ToLower(r.URL.Path), ".json")
	if isJSON {
		w.Header().Set("Content-Security-Policy", tapDeskAPICSP)
	}
	if _, ok := s.requireDeskAuth(w, r, isJSON); !ok {
		return
	}
	if isJSON {
		s.refuseJSON(w, http.StatusNotFound, "", "task endpoint not found")
		return
	}
	s.renderDeskTaskNotFoundHTML(w, r)
}

func (s *tapServer) handleDeskTaskJSON(w http.ResponseWriter, r *http.Request, rawID string) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "task detail JSON is read-only (GET only)")
		return
	}
	if strings.Contains(rawID, "%") || !isValidDeskTaskID(rawID) {
		s.refuseJSON(w, http.StatusNotFound, "", "task not found")
		return
	}
	snap, found, err := s.buildTaskDetailSnapshot(r.Context(), ident, rawID, s.now())
	if err != nil {
		s.logf("tap: load task %s: %v", rawID, err)
		s.refuseJSON(w, http.StatusInternalServerError, rawID, "could not load task details")
		return
	}
	if !found {
		s.refuseJSON(w, http.StatusNotFound, rawID, "task not found")
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		s.logf("tap: encode task detail JSON %s: %v", rawID, err)
		s.refuseJSON(w, http.StatusInternalServerError, rawID, "could not encode task detail JSON")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

func (s *tapServer) handleDeskTaskHTML(w http.ResponseWriter, r *http.Request, rawID string) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "task page is read-only (GET only)")
		return
	}
	if strings.Contains(rawID, "%") || !isValidDeskTaskID(rawID) {
		s.renderDeskTaskNotFoundHTML(w, r)
		return
	}
	snap, found, err := s.buildTaskDetailSnapshot(r.Context(), ident, rawID, s.now())
	if err != nil {
		s.logf("tap: load task page %s: %v", rawID, err)
		s.renderDeskTaskErrorHTML(w, r, http.StatusInternalServerError, "Task error", "Could not load task details.")
		return
	}
	if !found {
		s.renderDeskTaskNotFoundHTML(w, r)
		return
	}
	nonce := newTapCSPNonce()
	snap.CSPNonce = nonce
	snap.MetaCSP = tapInboxMetaCSP(nonce)
	snap.InlineCSS = tapInboxInlineCSS()
	snap.InlineJS = tapTaskDetailInlineJS()

	var buf bytes.Buffer
	if err := tapTaskDetailTmpl.Execute(&buf, snap); err != nil {
		s.logf("tap: render task page %s: %v", rawID, err)
		s.renderDeskTaskErrorHTML(w, r, http.StatusInternalServerError, "Task error", "Could not render the task page.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(buf.Bytes())
	}
}

func (s *tapServer) renderDeskTaskNotFoundHTML(w http.ResponseWriter, r *http.Request) {
	s.renderDeskTaskErrorHTML(w, r, http.StatusNotFound, "Task not found", "No task exists for this identifier.")
}

func (s *tapServer) renderDeskTaskErrorHTML(w http.ResponseWriter, r *http.Request, status int, title, body string) {
	nonce := newTapCSPNonce()
	data := struct {
		CSPNonce  string
		MetaCSP   string
		InlineCSS template.CSS
		Title     string
		Body      string
	}{
		CSPNonce:  nonce,
		MetaCSP:   tapInboxMetaCSP(nonce),
		InlineCSS: tapInboxInlineCSS(),
		Title:     title,
		Body:      body,
	}
	var buf bytes.Buffer
	if err := tapTaskErrorTmpl.Execute(&buf, data); err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(title + ": " + body))
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

// handleDeskTasksResolve performs bounded live-store existence lookups for
// candidate task IDs so /desk chat and detail views linkify only real tasks.
func (s *tapServer) handleDeskTasksResolve(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "task ID resolution requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskTasksResolveRequest
	if err := decodeStrictJSONBody(w, r, deskResolvePostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid task resolve payload")
		return
	}
	if len(req.IDs) > deskResolveMaxBatch {
		s.refuseJSON(w, http.StatusBadRequest, "", fmt.Sprintf("too many task IDs (max %d)", deskResolveMaxBatch))
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, "", reason)
		return
	}

	deduped := make([]string, 0, len(req.IDs))
	seen := make(map[string]bool, len(req.IDs))
	for _, raw := range req.IDs {
		if !isValidDeskTaskID(raw) {
			s.refuseJSON(w, http.StatusBadRequest, "", "invalid task ID in resolve request")
			return
		}
		if !seen[raw] {
			seen[raw] = true
			deduped = append(deduped, raw)
		}
	}

	resolved, err := s.resolveTaskBatch(r.Context(), deduped)
	if err != nil {
		s.logf("tap: resolve tasks: %v", err)
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not resolve task IDs")
		return
	}
	if resolved == nil {
		resolved = map[string]deskResolvedTask{}
	}
	writeWebAuthnJSON(w, http.StatusOK, deskTasksResolveResponse{
		OK:    true,
		Tasks: resolved,
	})
}

func (s *tapServer) verifySelfHostNoteAssertion(
	w http.ResponseWriter,
	r *http.Request,
	ident tapIdentity,
	task string,
	target webAuthnApprovalTarget,
	challengeID string,
	assertion *webAuthnAssertionPayload,
) (tapPasskey, bool) {
	if !ident.SelfHost {
		return tapPasskey{}, true
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, task, "self-host WebAuthn passkey mode is not active")
		return tapPasskey{}, false
	}
	challengeID = strings.TrimSpace(challengeID)
	if challengeID == "" || assertion == nil {
		s.refuseJSON(w, http.StatusForbidden, task, "a fresh WebAuthn passkey assertion is required for self-host task notes")
		return tapPasskey{}, false
	}
	now := s.now()
	ch, err := s.consumeWebAuthnChallenge(challengeID, webAuthnPurposeApproval, ident.SessionID, "", &target, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, task, "no active operator passkeys enrolled")
		return tapPasskey{}, false
	}
	pk, err := verifyWebAuthnAssertion(*assertion, activePasskeys, ch.Challenge, rpID, origin, tapCfg.SelfHostWebAuthnRequireUV, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	return pk, true
}

func validateDeskTaskNoteTarget(rawID, rawText string) (normalized string, target webAuthnApprovalTarget, status int, errMsg string) {
	if rawID == layer2Target {
		return "", webAuthnApprovalTarget{}, http.StatusForbidden, "Layer 2 coordinator target does not accept task notes"
	}
	if strings.Contains(rawID, "%") || !isValidDeskTaskID(rawID) {
		return "", webAuthnApprovalTarget{}, http.StatusNotFound, "task not found"
	}
	norm, st, msg := normalizeDeskTaskNoteText(rawText)
	if msg != "" {
		return "", webAuthnApprovalTarget{}, st, msg
	}
	tgt := webAuthnApprovalTarget{
		Kind:     tapKindNote,
		Task:     rawID,
		Action:   "note",
		Ref:      "note",
		TextHash: sha256HexString(norm),
	}
	return norm, tgt, 0, ""
}

// handleDeskTaskNoteAssertionOptions mints a fresh, single-use, session-bound
// WebAuthn challenge bound to exact (task ID, normalized note SHA-256).
func (s *tapServer) handleDeskTaskNoteAssertionOptions(w http.ResponseWriter, r *http.Request, rawID string) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "task note assertion options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	if !ident.SelfHost {
		s.refuseJSON(w, http.StatusForbidden, "", "per-action WebAuthn assertions are only used for self-host sessions")
		return
	}
	var req deskTaskNoteAssertionOptionsRequest
	if err := decodeStrictJSONBody(w, r, deskNotePostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid task note assertion options payload")
		return
	}
	_, target, status, errMsg := validateDeskTaskNoteTarget(rawID, req.Text)
	if errMsg != "" {
		safeTask := ""
		if isValidDeskTaskID(rawID) {
			safeTask = rawID
		}
		s.refuseJSON(w, status, safeTask, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, rawID, reason)
		return
	}
	if !s.selfHostNeedsAssertion(ident, false) {
		writeNoAssertionNeeded(w)
		return
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, rawID, "self-host WebAuthn mode is not active")
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, rawID, "no active operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, rawID, err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeApproval, ident.SessionID, "", &target, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, rawID, "could not mint task note approval challenge")
		return
	}
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"publicKey": map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rpId":             rpID,
			"timeout":          int(tapWebAuthnChallengeTTL.Milliseconds()),
			"userVerification": webAuthnUserVerification(tapCfg.SelfHostWebAuthnRequireUV),
			"allowCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

// handleDeskTaskNote handles human-gated operator note additions via
// POST /desk/tasks/<id>/note.
func (s *tapServer) handleDeskTaskNote(w http.ResponseWriter, r *http.Request, rawID string) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "task note addition requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskTaskNoteRequest
	if err := decodeStrictJSONBody(w, r, deskNotePostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid task note payload")
		return
	}
	normalized, target, status, errMsg := validateDeskTaskNoteTarget(rawID, req.Text)
	if errMsg != "" {
		safeTask := ""
		if isValidDeskTaskID(rawID) {
			safeTask = rawID
		}
		s.refuseJSON(w, status, safeTask, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, rawID, reason)
		return
	}

	var approvedBy *tapPasskey
	if s.selfHostMustVerify(ident, func() bool { return false }, req.WebAuthnChallengeID != "" || req.WebAuthnAssertion != nil) {
		pk, assertOK := s.verifySelfHostNoteAssertion(w, r, ident, rawID, target, req.WebAuthnChallengeID, req.WebAuthnAssertion)
		if !assertOK {
			return
		}
		approvedBy = &pk
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	_, found, err := s.loadTaskRecord(r.Context(), rawID)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, rawID, "could not verify task existence")
		return
	}
	if !found {
		s.refuseJSON(w, http.StatusNotFound, rawID, "task not found")
		return
	}

	operator := s.fullCfg.operatorName()
	via := formatTapVia(ident, approvedBy)
	formattedNote := fmt.Sprintf("NOTE [%s] via %s: %s", operator, via, normalized)
	if err := s.writeDeskTaskNote(r.Context(), rawID, operator, formattedNote); err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, rawID, "could not save task note: "+err.Error())
		return
	}

	s.invalidateInboxCache()
	msg := fmt.Sprintf("Added note to %s as %s via %s.", rawID, operator, via)
	s.logf("tap: %s", msg)
	writeWebAuthnJSON(w, http.StatusOK, deskTaskNoteResponse{
		OK:      true,
		Task:    rawID,
		Note:    redactDeskFullText(formattedNote),
		Message: msg,
	})
}

func taskStatusTone(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case StatusClosed:
		return "ok"
	case StatusNeedsMe:
		return "high"
	case StatusBlocked:
		return "crit"
	case StatusInProgress:
		return "med"
	case "paused":
		return "warn"
	default:
		return ""
	}
}

func encodeTaskIndexAttr(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	b, err := json.Marshal(inboxTaskLinkIndex{KnownIDs: ids})
	if err != nil {
		return ""
	}
	return string(b)
}

var tapTaskDetailFuncs = func() template.FuncMap {
	m := template.FuncMap{}
	for k, v := range tapInboxFuncs {
		m[k] = v
	}
	m["taskStatusTone"] = taskStatusTone
	m["taskIndexJSON"] = encodeTaskIndexAttr
	m["validTaskID"] = isValidDeskTaskID
	m["taskPath"] = deskTaskPath
	m["prioVal"] = func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	return m
}()

var tapTaskErrorTmpl = template.Must(template.New("task-error").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<meta name="theme-color" content="#f6f8fa" media="(prefers-color-scheme: light)">
<meta name="theme-color" content="#0d1117" media="(prefers-color-scheme: dark)">
<link rel="icon" type="image/svg+xml" href="/desk/icon.svg">
<title>{{.Title}} · Quartermaster Desk</title>
<style nonce="{{.CSPNonce}}">{{.InlineCSS}}</style>
</head>
<body>
<header class="app-header">
  <div class="header-inner">
    <div class="top">
      <div class="brand">
        <a class="btn btn-sm task-back-link" href="/desk">← Back to Desk</a>
        <h1>Quartermaster Desk</h1>
      </div>
    </div>
  </div>
</header>
<main class="task-detail-shell">
  <article class="card task-error-card">
    <h2 class="task-hero-title">{{.Title}}</h2>
    <p class="details">{{.Body}}</p>
    <div class="actions">
      <a class="btn btn-primary" href="/desk">← Back to Desk</a>
    </div>
  </article>
</main>
</body>
</html>`))

var tapTaskDetailTmpl = template.Must(template.New("task-detail").Funcs(tapTaskDetailFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<meta name="apple-mobile-web-app-capable" content="yes">
<meta name="mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-status-bar-style" content="black-translucent">
<meta name="apple-mobile-web-app-title" content="Quartermaster">
<meta name="theme-color" content="#f6f8fa" media="(prefers-color-scheme: light)">
<meta name="theme-color" content="#0d1117" media="(prefers-color-scheme: dark)">
<link rel="manifest" href="/desk/manifest.webmanifest">
<link rel="icon" type="image/svg+xml" href="/desk/icon.svg">
<link rel="apple-touch-icon" href="/desk/icon.svg">
<title>{{.Task.ID}}{{if .Task.Title}} — {{.Task.Title}}{{end}} · Quartermaster Desk</title>
<style nonce="{{.CSPNonce}}">{{.InlineCSS}}</style>
</head>
<body>
<header class="app-header">
  <div class="header-inner">
    <div class="top">
      <div class="brand">
        <a class="btn btn-sm task-back-link" href="{{if .ActivityBack}}{{.ActivityBack}}{{else}}/desk{{end}}">← Back to Desk</a>
        <h1 class="task-header-id mono">{{.Task.ID}}</h1>
      </div>
      <div class="controls">
        <div class="desk-seg" role="group" aria-label="Task text format">
          <button type="button" id="task-format-md-btn" class="desk-seg-btn active" data-task-format="markdown" aria-pressed="true" title="Render description and notes as Markdown">Markdown</button>
          <button type="button" id="task-format-raw-btn" class="desk-seg-btn" data-task-format="raw" aria-pressed="false" title="Show raw plain-text description and notes">Raw</button>
        </div>
        <a class="btn btn-sm" id="task-refresh" href="/desk/tasks/{{.Task.ID}}">Refresh</a>
        <a class="btn btn-sm" href="/desk/tasks/{{.Task.ID}}.json">JSON</a>
        {{if .Viewer.SelfHost}}<button type="button" id="qm-lock-btn" class="btn btn-sm" title="Lock this passkey session immediately">Lock</button>{{end}}
      </div>
    </div>
  </div>
</header>

<main id="qm-shell" class="task-detail-shell" data-task-id="{{.Task.ID}}"{{if .Viewer.SelfHost}} data-self-host="1"{{end}}{{if gt (len .KnownTaskIDs) 0}} data-task-index="{{taskIndexJSON .KnownTaskIDs}}"{{end}}>
  {{range .Warnings}}
  <div class="warn-banner">{{.}}</div>
  {{end}}

  <div id="task-detail-notice" class="task-detail-notice hidden" role="status" aria-live="polite"></div>

  <article id="task-hero-card" class="card task-hero-card" data-question-task="{{.Task.ID}}">
    <div class="card-meta task-hero-meta">
      <span class="task mono" id="task-hero-id">{{.Task.ID}}</span>
      <button type="button" class="btn btn-xs copy-btn" data-copy="{{.Task.ID}}" aria-label="Copy task ID {{.Task.ID}}">Copy ID</button>
      <span id="task-status-badge" class="tag {{taskStatusTone .Task.Status}}">{{statusWords .Task.Status}}</span>
      <span class="tag prio-tag">P{{.Task.Priority}}</span>
      {{if and .Task.Type (ne .Task.Type "task")}}<span class="tag">{{.Task.Type}}</span>{{end}}
      {{if .Task.Repo}}<span class="tag mono">{{.Task.Repo}}</span>{{end}}
      {{if .Task.Age}}<span class="tag age-tag"{{if ageTitle .Task.Age .Task.OpenAge}} title="{{ageTitle .Task.Age .Task.OpenAge}}"{{end}}>{{.Task.Age}}</span>{{end}}
      {{if .Task.Profile}}<span class="tag" title="{{.ProfileText}}">{{.Task.Profile}} profile</span>{{end}}{{if .Breaker}}<span class="tag crit">paused by a circuit breaker: {{.Breaker}}</span>{{end}}
    </div>

    {{if .Task.Title}}<h2 class="task-hero-title">{{.Task.Title}}</h2>{{end}}

    <div class="task-meta-grid">
      {{if not .Task.CreatedAt.IsZero}}<span><strong>Opened:</strong> <time datetime="{{.Task.CreatedAt.UTC.Format "2006-01-02T15:04:05Z"}}">{{fmtStamp .Task.CreatedAt}}</time></span>{{end}}
      {{if not .Task.UpdatedAt.IsZero}}<span><strong>Updated:</strong> <time datetime="{{.Task.UpdatedAt.UTC.Format "2006-01-02T15:04:05Z"}}">{{fmtStamp .Task.UpdatedAt}}</time></span>{{end}}
      {{if not .Task.ClosedAt.IsZero}}<span><strong>Closed:</strong> <time datetime="{{.Task.ClosedAt.UTC.Format "2006-01-02T15:04:05Z"}}">{{fmtStamp .Task.ClosedAt}}</time></span>{{end}}
      {{if .Task.Aging}}<span><strong>Age:</strong> {{.Task.Aging}}</span>{{end}}
    </div>

    {{if gt (len .Task.LabelWords) 0}}
    <div class="task-labels-row" aria-label="About this task">
      {{range .Task.LabelWords}}<span class="tag">{{.}}</span>{{end}}
    </div>
    {{end}}

    {{if .Task.CloseReason}}
    <div id="task-close-reason-box" class="task-close-reason">
      <strong>Close reason:</strong> <span id="task-close-reason-text" class="task-md-inline" data-task-raw="{{.Task.CloseReason}}">{{.Task.CloseReason}}</span>
    </div>
    {{end}}

    <div class="actions task-action-bar">
      <a class="btn btn-sm btn-primary" id="task-ask-desk-link" href="/desk?ask={{.Task.ID}}">Ask Desk about {{.Task.ID}}</a>
      {{if .Execution.HasWorker}}
      <a class="btn btn-sm" id="task-nudge-link" href="/desk?ask={{.Task.ID}}&amp;action=nudge">Nudge / Resume</a>
      {{end}}
      {{if .CanClose}}
      <button type="button" id="task-close-btn" class="btn btn-sm row-close-btn" data-close-task="{{.Task.ID}}" data-close-section="task-detail" aria-expanded="false" aria-label="Close {{.Task.ID}}">Close</button>
      {{end}}
    </div>
  </article>

  {{if .Prompt}}
  <section id="task-prompt-section">
    <div class="sec-head"><h2>Active Approval Prompt</h2></div>
    <article class="card{{if .Prompt.Countdown}} crit{{end}}">
      <div class="card-meta">
        {{if .Prompt.AgentKind}}<span class="tag">{{.Prompt.AgentKind}} {{.Prompt.AgentStatus}}</span>{{end}}
        {{if .Prompt.Countdown}}<span class="tag crit">auto-deny in {{.Prompt.Countdown}}</span>{{end}}
      </div>
      <pre>{{joinLines .Prompt.Lines}}</pre>
      <div class="opts">
        {{range .Prompt.Options}}
        <a class="opt-btn" href="{{.Path}}">
          <span class="opt-top">{{.Number}}. {{.Label}}</span>
        </a>
        {{end}}
      </div>
      <div class="hint">Tapping opens a live re-read confirm page before answering (one-time links expire {{fmtTime .Prompt.Expires}}).</div>
    </article>
  </section>
  {{end}}

  {{if .Question}}
  <section id="task-question-section">
    <div class="sec-head"><h2>Needs You · Decision Card</h2></div>
    {{$q := .Question}}
    {{$tone := stopTone $q.Stop $q.Critical}}
    <article class="card{{if eq $tone "crit"}} crit{{else if eq $tone "high"}} high{{end}}{{if $q.Parked}} parked{{end}}" data-task-decision-card="1">
      <div class="card-meta">
        {{if $q.Parked}}<span class="tag">{{if $q.ParkedReason}}{{$q.ParkedReason}}{{else}}parked{{end}}</span>{{end}}
        {{if $q.Critical}}<span class="tag crit">urgent</span>{{end}}
        {{if $q.Stop}}<span class="tag {{$tone}}">stop line: {{$q.Stop}}</span>{{end}}
        {{if eq $q.Kind "run"}}<span class="tag warn">a command to run</span>
        {{else if eq $q.Kind "structured"}}<span class="tag med">decide</span>
        {{else if eq $q.Kind "options"}}<span class="tag med">decide</span>
        {{else if $q.Tappable}}<span class="tag med">question</span>
        {{else}}<span class="tag">read-only</span>{{end}}
      </div>
      <div class="details">{{$q.Question}}</div>
      {{if $q.Details}}<div class="details">{{$q.Details}}</div>{{end}}
      {{if $q.RunCommand}}
      <div class="run-box">
        <pre id="run-{{$q.Task}}">{{$q.RunCommand}}</pre>
        <div class="actions">
          <button type="button" class="btn copy-btn" data-copy="{{$q.RunCommand}}">Copy command</button>
        </div>
      </div>
      {{end}}
      {{if $q.Recommendation}}
      <div class="rec">
        <strong>Recommendation: Option {{$q.Recommendation.Option}}</strong>
        {{if $q.Recommendation.Rationale}}{{$q.Recommendation.Rationale}}{{end}}
      </div>
      {{end}}
      {{if $q.Evidence}}
      <div class="ev-card">
        {{if $q.Evidence.IaC}}
        <div class="ev-title">
          <span>IaC Preview{{if $q.Evidence.IaC.Tool}} · {{$q.Evidence.IaC.Tool}}{{end}}{{if $q.Evidence.IaC.Target}} ({{$q.Evidence.IaC.Target}}){{end}}</span>
          {{if $q.Evidence.IaC.Summary}}<span class="tag">{{$q.Evidence.IaC.Summary}}</span>{{end}}
        </div>
        <div class="iac-counts">
          <span class="iac-pill iac-c">+{{$q.Evidence.IaC.Create}} create</span>
          <span class="iac-pill iac-u">~{{$q.Evidence.IaC.Update}} update</span>
          <span class="iac-pill iac-r">↻{{$q.Evidence.IaC.Replace}} replace</span>
          <span class="iac-pill iac-d">-{{$q.Evidence.IaC.Delete}} delete</span>
        </div>
        {{if $q.Evidence.IaC.Excerpt}}<pre>{{$q.Evidence.IaC.Excerpt}}</pre>{{end}}
        {{end}}
        {{if $q.Evidence.CostEstimate}}<div class="card-sub"><strong>Cost estimate:</strong> {{$q.Evidence.CostEstimate}}</div>{{end}}
        {{if $q.Evidence.PlanDigest}}
        <div class="card-sub">
          <strong>Plan digest:</strong> <code>{{shortDigest $q.Evidence.PlanDigest}}</code>
          {{if $q.Evidence.PlanApprovePath}} · <a href="{{$q.Evidence.PlanApprovePath}}">Review &amp; approve plan →</a>{{end}}
        </div>
        {{end}}
        {{if or $q.Evidence.PRURL (gt (len $q.Evidence.RunURLs) 0) (gt (len $q.Evidence.Links) 0)}}
        <div class="ev-links" aria-label="External evidence links">
          {{if $q.Evidence.PRURL}}<a class="ev-link" href="{{$q.Evidence.PRURL}}" target="_blank" rel="noopener noreferrer">Open PR ↗</a>{{end}}
          {{range runLinks $q.Evidence.RunURLs}}<a class="ev-link ev-link-run" href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Label}} ↗</a>{{end}}
          {{range $q.Evidence.Links}}<a class="ev-link" href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Label}} ↗</a>{{end}}
        </div>
        {{end}}
      </div>
      {{end}}
      {{if gt (len $q.Options) 0}}
      <div class="opts">
        {{range $q.Options}}
          {{if .Path}}
          <a class="opt-btn{{if .Recommended}} rec-opt{{end}}" href="{{.Path}}">
            <span class="opt-top">
              <span>{{.Number}}. {{.Label}}</span>
              {{if .Recommended}}<span class="tag med">Recommended</span>{{end}}
            </span>
            {{if .Description}}<span class="opt-desc">{{.Description}}</span>{{end}}
          </a>
          {{else}}
          <div class="opt-btn readonly{{if .Recommended}} rec-opt{{end}}">
            <span class="opt-top">
              <span>{{.Number}}. {{.Label}}</span>
              {{if .Recommended}}<span class="tag med">Recommended</span>{{end}}
            </span>
            {{if .Description}}<span class="opt-desc">{{.Description}}</span>{{end}}
          </div>
          {{end}}
        {{end}}
        {{if $q.FreeText}}
        <a class="opt-btn" href="{{$q.FreeText.Path}}">
          <span class="opt-top">Answer with free text…</span>
          <span class="opt-desc">Write prose instead of or alongside an option (up to {{$q.FreeText.MaxChars}} chars)</span>
        </a>
        {{end}}
      </div>
      {{if $q.Expires}}<div class="hint">Tapping opens a live re-read confirm page before answering (one-time links expire {{fmtTime $q.Expires}}).</div>{{end}}
      {{else if eq $q.Kind "free_text"}}
      {{if gt (len $q.Lines) 1}}<pre>{{joinLines $q.Lines}}</pre>{{end}}
      {{if $q.FreeText}}
      <div class="actions"><a class="btn btn-primary" href="{{$q.FreeText.Path}}">Answer with free text →</a></div>
      <div class="hint">Opens a live re-read confirm page with a free-text field (up to {{$q.FreeText.MaxChars}} chars; expires {{fmtTime $q.Expires}}).</div>
      {{end}}
      {{end}}
    </article>
  </section>
  {{end}}

  <div class="task-detail-grid">
    <div class="task-detail-main">
      <section class="card task-body-card" id="task-description-section">
        <div class="sec-head"><h2>Description</h2></div>
        {{if .Task.Description}}
        <div class="task-md-block msg-raw" data-task-md="description" data-task-raw="{{.Task.Description}}">{{.Task.Description}}</div>
        {{else}}
        <div class="sec-empty">No description recorded.</div>
        {{end}}
      </section>

      {{if .Task.Design}}
      <section class="card task-body-card" id="task-design-section">
        <div class="sec-head"><h2>Design</h2></div>
        <div class="task-md-block msg-raw" data-task-md="design" data-task-raw="{{.Task.Design}}">{{.Task.Design}}</div>
      </section>
      {{end}}

      {{if .Task.AcceptanceCriteria}}
      <section class="card task-body-card" id="task-acceptance-section">
        <div class="sec-head"><h2>Acceptance Criteria</h2></div>
        <div class="task-md-block msg-raw" data-task-md="acceptance_criteria" data-task-raw="{{.Task.AcceptanceCriteria}}">{{.Task.AcceptanceCriteria}}</div>
      </section>
      {{end}}

      {{if gt (len .Milestones) 0}}
      <section class="card task-body-card" id="task-milestones-section">
        <div class="sec-head"><h2>Recent Milestones ({{len .Milestones}})</h2></div>
        <ul class="ms-list">
          {{range .Milestones}}
          <li class="ms-item">
            <span class="ms-dot {{milestoneTone .Status}}"></span>
            {{if .Phase}}<strong>{{.Phase}}</strong>{{end}}
            <span class="task-md-inline" data-task-raw="{{.Summary}}">{{.Summary}}</span>
            {{if .At}}<span class="card-sub ms-at">{{.At}}</span>{{end}}
          </li>
          {{end}}
        </ul>
      </section>
      {{end}}

      <section class="card task-body-card" id="task-notes-section">
        <div class="sec-head"><h2>History</h2></div>
        <div id="task-notes-list" class="task-notes-list">
          {{if eq (len .History) 0}}
          <div class="sec-empty">Nothing has happened yet.</div>
          {{else}}
          {{range .History}}
          {{if .Routine}}
          <details class="task-history-routine">
            <summary>{{.Text}}{{if .When}} · {{.When}}{{end}}</summary>
            <div class="task-history-detail">{{.Detail}}</div>
          </details>
          {{else}}
          <article class="task-note-card task-history-{{.Kind}}">
            {{if .When}}<div class="task-note-meta"><time datetime="{{.At.UTC.Format "2006-01-02T15:04:05Z"}}">{{.When}}</time></div>{{end}}
            <div class="task-note-body">{{if .Link}}<a href="{{.Link}}" target="_blank" rel="noopener noreferrer">{{.Text}} ↗</a>{{else}}{{.Text}}{{end}}</div>
            {{if .Detail}}<details class="task-history-more"><summary>Detail</summary><div class="task-history-detail">{{.Detail}}</div></details>{{end}}
          </article>
          {{end}}
          {{end}}
          {{end}}
        </div>
        {{if gt (len .Notes) 0}}
        <details class="task-raw-notes" id="task-raw-notes">
          <summary>Raw notes (<span id="task-notes-count">{{len .Notes}}</span>) — the markers and hashes agents read</summary>
          {{range .Notes}}
          <article class="task-note-card" data-note-seq="{{.Seq}}">
            {{if or .Actor (not .CreatedAt.IsZero)}}
            <div class="task-note-meta">
              {{if .Actor}}<span class="tag mono">{{.Actor}}</span>{{end}}
              {{if not .CreatedAt.IsZero}}<time datetime="{{.CreatedAt.UTC.Format "2006-01-02T15:04:05Z"}}">{{fmtStamp .CreatedAt}}</time>{{end}}
            </div>
            {{end}}
            <div class="task-note-body task-md-block msg-raw" data-task-md="note" data-task-raw="{{.Body}}">{{.Body}}</div>
          </article>
          {{end}}
        </details>
        {{end}}

        {{if .CanAddNote}}
        <form id="task-add-note-form" class="task-note-form" autocomplete="off">
          <label class="inline-close-label" for="task-note-input">Add operator note</label>
          <textarea id="task-note-input" class="composer-input task-note-textarea" rows="3" maxlength="2000" placeholder="Add a factual note, decision, or follow-up…"></textarea>
          <div class="task-note-form-foot">
            <span id="task-note-status" class="inline-close-status" role="status" aria-live="polite"></span>
            <button type="submit" id="task-note-submit" class="btn btn-sm btn-primary">Add Note</button>
          </div>
        </form>
        {{end}}
      </section>
    </div>

    <aside class="task-detail-side" aria-label="Execution state and task relations">
      <section class="card task-side-card" id="task-execution-section">
        <div class="sec-head"><h2>Execution &amp; Worker</h2></div>
        <div class="card-meta">
          {{if .Execution.Group}}<span class="tag {{fleetGroupTone .Execution.Group}}">{{.Execution.Group}}</span>{{end}}
          {{if .Execution.Stage}}<span class="tag {{stageTone .Execution.Stage}}">{{.Execution.Stage}}</span>{{end}}
          {{if .Execution.AgentKind}}<span class="tag">{{.Execution.AgentKind}} {{.Execution.AgentStatus}}</span>{{end}}
          {{$modelLbl := workerModelLabel .Execution.WorkerProvider .Execution.WorkerModel}}{{if $modelLbl}}<span class="tag mono worker-model-tag" title="Active worker model">{{$modelLbl}}</span>{{end}}
          {{if .Execution.QuotaWait}}<span class="tag {{quotaWaitTone .Execution.QuotaWait}} worker-quota-tag"{{if .Execution.QuotaWait.Reason}} title="{{.Execution.QuotaWait.Reason}}"{{end}}>{{.Execution.QuotaWait.Label}}</span>{{end}}
          {{if .Execution.RollingOut}}<span class="tag high">rolling out</span>{{end}}
          {{if .Execution.Stale}}<span class="tag warn">stale</span>{{end}}
        </div>
        {{if .Execution.WorkerSummary}}<div class="card-sub">{{.Execution.WorkerSummary}}</div>{{end}}
        {{if and .Execution.QuotaWait .Execution.QuotaWait.Reason}}<div class="card-sub">{{.Execution.QuotaWait.Reason}}</div>{{end}}
        {{if not .Execution.HasWorker}}
        <div class="card-sub">No active worker currently attached.</div>
        {{end}}
      </section>

      {{if gt (len .Execution.PRs) 0}}
      <section class="card task-side-card" id="task-prs-section">
        <div class="sec-head"><h2>Pull Requests ({{len .Execution.PRs}})</h2></div>
        <div class="task-rel-list">
          {{range .Execution.PRs}}
          <div class="task-pr-item">
            <div class="card-meta">
              {{if .URL}}<a class="task-pr-link" href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{if .Name}}{{.Name}}{{else}}PR #{{.Number}}{{end}} ↗</a>{{else}}<span class="mono">{{if .Name}}{{.Name}}{{else}}PR #{{.Number}}{{end}}</span>{{end}}
              {{if .State}}<span class="tag{{if eq .State "merged"}} ok{{else if eq .State "open"}} med{{end}}">{{.State}}</span>{{end}}
              {{if .Draft}}<span class="tag">draft</span>{{end}}
              {{if .ReviewState}}<span class="tag">{{.ReviewState}}</span>{{end}}
              {{if .AutoMerge}}<span class="tag">auto-merge</span>{{end}}
            </div>
            {{if .Title}}<div class="fleet-row-title">{{.Title}}</div>{{end}}
            <div class="card-sub">
              {{.ChecksSummary}}
            </div>
          </div>
          {{end}}
        </div>
      </section>
      {{end}}

      {{if gt (len .PendingPlans) 0}}
      <section class="card task-side-card" id="task-plans-section">
        <div class="sec-head"><h2>Pending Plans ({{len .PendingPlans}})</h2></div>
        <div class="task-rel-list">
          {{range .PendingPlans}}
          <div class="task-rel-item">
            <a class="task-id-link mono" href="{{.ApprovePath}}">{{.ShortDigest}}</a>
            {{if .Stop}}<span class="tag crit">stops for you: {{.Stop}}</span>{{end}}
            <span class="tag warn">{{.Status}}</span>
            <a class="btn btn-xs" href="{{.ApprovePath}}">Review →</a>
          </div>
          {{end}}
        </div>
      </section>
      {{end}}

      <section class="card task-side-card" id="task-relations-section">
        <div class="sec-head"><h2>Relations &amp; Dependencies</h2></div>
        {{if .Task.ChildProgress}}
        <div class="vis-prog">
          <span class="vis-prog-label mono">{{.Task.ChildProgress.Label}} subtasks done</span>
          <span class="vis-bar" role="progressbar" aria-valuenow="{{.Task.ChildProgress.Done}}" aria-valuemin="0" aria-valuemax="{{.Task.ChildProgress.Total}}" aria-label="Subtask progress {{.Task.ChildProgress.Label}}">
            <span class="vis-bar-fill w-{{.Task.ChildProgress.WidthBucket}}"></span>
          </span>
        </div>
        {{end}}

        {{if gt (len .Relations.Parents) 0}}
        <div class="task-rel-group">
          <div class="row-detail-label">Parents ({{len .Relations.Parents}})</div>
          <div class="task-rel-list">
            {{range .Relations.Parents}}{{template "taskRefRow" .}}{{end}}
          </div>
        </div>
        {{else if .Relations.Parent}}
        <div class="task-rel-group">
          <div class="row-detail-label">Parent</div>
          <div class="task-rel-list">
            {{template "taskRefRow" .Relations.Parent}}
          </div>
        </div>
        {{end}}

        {{if gt (len .Relations.Children) 0}}
        <div class="task-rel-group">
          <div class="row-detail-label">Children / Subtasks ({{len .Relations.Children}})</div>
          <div class="task-rel-list">
            {{range .Relations.Children}}{{template "taskRefRow" .}}{{end}}
          </div>
        </div>
        {{end}}

        {{if gt (len .Relations.BlockedBy) 0}}
        <div class="task-rel-group">
          <div class="row-detail-label">Blocked By ({{len .Relations.BlockedBy}})</div>
          <div class="task-rel-list">
            {{range .Relations.BlockedBy}}{{template "taskRefRow" .}}{{end}}
          </div>
        </div>
        {{end}}

        {{if gt (len .Relations.Blocks) 0}}
        <div class="task-rel-group">
          <div class="row-detail-label">Blocks ({{len .Relations.Blocks}})</div>
          <div class="task-rel-list">
            {{range .Relations.Blocks}}{{template "taskRefRow" .}}{{end}}
          </div>
        </div>
        {{end}}

        {{if gt (len .Relations.Related) 0}}
        <div class="task-rel-group">
          <div class="row-detail-label">Related ({{len .Relations.Related}})</div>
          <div class="task-rel-list">
            {{range .Relations.Related}}{{template "taskRefRow" .}}{{end}}
          </div>
        </div>
        {{end}}

        {{if and (not .Relations.Parent) (eq (len .Relations.Children) 0) (eq (len .Relations.BlockedBy) 0) (eq (len .Relations.Blocks) 0) (eq (len .Relations.Related) 0)}}
        <div class="sec-empty">No parent, child, or blocking dependencies recorded.</div>
        {{end}}
      </section>

      {{if gt (len .Delegations) 0}}
      <section class="card task-side-card" id="task-delegations-section">
        <div class="sec-head"><h2>Delegations ({{len .Delegations}})</h2></div>
        <div class="task-rel-list">
          {{range .Delegations}}
          <div class="task-pr-item">
            <div class="card-meta">
              <span class="task mono">{{.ID}}</span>
              <span class="tag {{delegationTone .State .Canceled}}">{{if .Canceled}}canceled{{else}}{{.State}}{{end}}</span>
              {{if .NeedsAck}}<span class="tag warn">unacked</span>{{end}}
            </div>
            {{if .Goal}}<div class="dlg-goal">{{.Goal}}</div>{{end}}
            {{if .Summary}}<div class="dlg-summary">{{.Summary}}</div>{{end}}
            {{if .Error}}<div class="dlg-summary dlg-error">{{.Error}}</div>{{end}}
          </div>
          {{end}}
        </div>
      </section>
      {{end}}
    </aside>
  </div>
{{define "taskRefRow"}}
<div class="task-rel-item">
  {{if .Path}}<a class="task-id-link mono" href="{{.Path}}">{{.ID}}</a>{{else}}<span class="mono">{{.ID}}</span>{{end}}
  {{if .Status}}<span class="tag {{taskStatusTone .Status}}">{{.Status}}</span>{{end}}
  {{if .Priority}}<span class="tag prio-tag">P{{prioVal .Priority}}</span>{{end}}
  {{if .Title}}<span class="task-rel-title">{{.Title}}</span>{{end}}
</div>
{{end}}
</main>

<footer class="app-footer">
  <span>Viewing as {{.Viewer.As}} from {{.Viewer.Device}}{{if .Viewer.SelfHost}} (passkey{{if .Viewer.PasskeyLabel}}: {{.Viewer.PasskeyLabel}}{{end}}){{end}}</span>
  <span>Updated {{fmtStamp .GeneratedAt}} · <a href="/desk/tasks/{{.Task.ID}}.json">JSON</a> · <a href="/desk">Desk</a></span>
</footer>

<script nonce="{{.CSPNonce}}">{{.InlineJS}}</script>
</body>
</html>`))
