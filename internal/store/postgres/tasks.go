package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *TaskStore implements store.TaskStore.
var _ store.TaskStore = (*TaskStore)(nil)

const (
	// taskShortIDLen is the length of the random <short-id> in generated IDs.
	taskShortIDLen = 5
	// taskIDAttempts bounds collision retries when inserting a generated ID.
	taskIDAttempts = 12
	// ExternalDepPrefix marks a dependency target outside this store.
	ExternalDepPrefix = "external:"

	repoLabelPrefix = "repo:"
	shortIDAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
)

// TaskStoreOptions configures a Postgres TaskStore.
type TaskStoreOptions struct {
	// Actor is recorded on notes and memories and used by Claim when the
	// caller supplies no actor.
	Actor string
	// DefaultRepoKey is the [repos] key naming the primary repository (empty
	// when none is configured). A task without a repo:<key> label belongs to
	// this repository for child-ID grouping and default ID prefixes.
	DefaultRepoKey string
	// Rand supplies randomness for generated short IDs (crypto/rand by default).
	Rand io.Reader
}

// TaskStore persists tasks, normalized notes, labels, dependencies, and
// memories in qm_core, as qm_worker or qm_app. It never deletes tasks. A task
// closes only through Close, which sets the close fields together; a status
// update to closed is refused with store.ErrCloseRequiresAuthority so nothing
// can skip them.
type TaskStore struct {
	db             *DB
	actor          string
	defaultRepoKey string
	rand           io.Reader
}

// NewTaskStore returns a TaskStore over db.
func NewTaskStore(db *DB, opts TaskStoreOptions) (*TaskStore, error) {
	if db == nil || db.pool == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	r := opts.Rand
	if r == nil {
		r = rand.Reader
	}
	return &TaskStore{
		db:             db,
		actor:          strings.TrimSpace(opts.Actor),
		defaultRepoKey: strings.TrimSpace(opts.DefaultRepoKey),
		rand:           r,
	}, nil
}

// ---------------------------------------------------------------------------
// Error mapping
// ---------------------------------------------------------------------------

// isCloseAuthorityPGError recognizes the close-guard refusals of a store
// below migration 11, which still has the guard trigger.
func isCloseAuthorityPGError(msg string) bool {
	rest, ok := strings.CutPrefix(strings.ToLower(msg), "wait_authority:")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	return strings.HasPrefix(rest, "direct closed insert forbidden") ||
		strings.HasPrefix(rest, "closed insert requires ") ||
		strings.HasPrefix(rest, "direct non-closed -> closed transition forbidden") ||
		strings.HasPrefix(rest, "close transition requires ") ||
		strings.HasPrefix(rest, "missing close_proof")
}

// mapPGError translates PostgreSQL errors into shared store sentinels.
func mapPGError(err error, what string) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "42501":
			if isCloseAuthorityPGError(pgErr.Message) {
				return fmt.Errorf("%s: %w: %s", what, store.ErrCloseRequiresAuthority, pgErr.Message)
			}
			return fmt.Errorf("%s: %w: %s", what, store.ErrUnauthorized, pgErr.Message)
		case pgErr.Code == "23505":
			return fmt.Errorf("%s: %w: %s", what, store.ErrAlreadyExists, pgErr.Message)
		case pgErr.Code == "23503":
			return fmt.Errorf("%s: %w: %s", what, store.ErrTaskNotFound, pgErr.Detail)
		case pgErr.Code == "23514", pgErr.Code == "23502", strings.HasPrefix(pgErr.Code, "22"):
			return fmt.Errorf("%s: %w: %s", what, store.ErrInvalidInput, pgErr.Message)
		case pgErr.Code == "40001", pgErr.Code == "40P01", pgErr.Code == "55P03":
			return fmt.Errorf("%s: %w: %s", what, store.ErrBusy, pgErr.Message)
		case strings.HasPrefix(pgErr.Code, "08"), strings.HasPrefix(pgErr.Code, "57P"):
			return fmt.Errorf("%s: %w: %s", what, store.ErrUnavailable, pgErr.Message)
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	if pgconn.SafeToRetry(err) || pgconn.Timeout(err) {
		return fmt.Errorf("%s: %w: %v", what, store.ErrUnavailable, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}

func (s *TaskStore) withTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.db.pool.Begin(ctx)
	if err != nil {
		return mapPGError(err, "begin task tx")
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return mapPGError(err, "commit task tx")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

const taskColumns = `t.id, t.title, t.description, t.design, t.acceptance_criteria, t.status,
	t.priority, t.issue_type, t.task_kind, t.assignee, COALESCE(t.parent_id, ''),
	t.incarnation, t.wait_gen, t.criteria_rev, t.criteria_digest, t.deliverable_digest,
	t.evidence_bundle_digest, t.verifier_context_digest, t.defer_until, t.pinned,
	t.ephemeral, t.is_template, t.close_admissions, t.exempt_admissions,
	t.last_close_eval_state, t.close_reason, t.closed_at, t.created_at, t.updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(row rowScanner) (store.Task, error) {
	var (
		t          store.Task
		deferUntil *time.Time
		closedAt   *time.Time
	)
	if err := row.Scan(
		&t.ID, &t.Title, &t.Description, &t.Design, &t.AcceptanceCriteria, &t.Status,
		&t.Priority, &t.Type, &t.TaskKind, &t.Assignee, &t.Parent,
		&t.Incarnation, &t.WaitGen, &t.CriteriaRev, &t.CriteriaDigest, &t.DeliverableDigest,
		&t.EvidenceBundleDigest, &t.VerifierContextDigest, &deferUntil, &t.Pinned,
		&t.Ephemeral, &t.IsTemplate, &t.CloseAdmissions, &t.ExemptAdmissions,
		&t.LastCloseEvalState, &t.CloseReason, &closedAt, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return store.Task{}, err
	}
	if deferUntil != nil {
		d := deferUntil.UTC()
		t.DeferUntil = &d
	}
	if closedAt != nil {
		t.ClosedAt = closedAt.UTC()
	}
	t.CreatedAt = t.CreatedAt.UTC()
	t.UpdatedAt = t.UpdatedAt.UTC()
	return t, nil
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// queryTasks runs sql (selecting taskColumns) and hydrates labels,
// dependencies, and (unless brief) the newline compatibility notes.
func (s *TaskStore) queryTasks(ctx context.Context, q queryer, brief bool, sql string, args ...any) ([]store.Task, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, mapPGError(err, "query tasks")
	}
	var tasks []store.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, mapPGError(err, "scan task")
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err, "iterate tasks")
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	if err := s.hydrate(ctx, q, tasks, brief); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (s *TaskStore) hydrate(ctx context.Context, q queryer, tasks []store.Task, brief bool) error {
	ids := make([]string, len(tasks))
	index := make(map[string]int, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
		index[t.ID] = i
	}

	rows, err := q.Query(ctx, `
		SELECT task_id, label FROM qm_core.task_labels
		WHERE task_id = ANY($1) ORDER BY task_id, label`, ids)
	if err != nil {
		return mapPGError(err, "query task labels")
	}
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			rows.Close()
			return mapPGError(err, "scan task label")
		}
		tasks[index[id]].Labels = append(tasks[index[id]].Labels, label)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return mapPGError(err, "iterate task labels")
	}

	rows, err = q.Query(ctx, `
		SELECT task_id, COALESCE(depends_on_task_id, depends_on_external), dep_type,
		       depends_on_external IS NOT NULL
		FROM qm_core.task_dependencies
		WHERE task_id = ANY($1) ORDER BY task_id, id`, ids)
	if err != nil {
		return mapPGError(err, "query task dependencies")
	}
	for rows.Next() {
		var (
			id string
			d  store.Dependency
		)
		if err := rows.Scan(&id, &d.DependsOn, &d.Type, &d.IsExternal); err != nil {
			rows.Close()
			return mapPGError(err, "scan task dependency")
		}
		tasks[index[id]].Dependencies = append(tasks[index[id]].Dependencies, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return mapPGError(err, "iterate task dependencies")
	}

	if brief {
		return nil
	}
	notes, err := s.queryNotes(ctx, q, `WHERE task_id = ANY($1)`, ids)
	if err != nil {
		return err
	}
	byTask := make(map[string][]store.TaskNote, len(tasks))
	for _, n := range notes {
		byTask[n.TaskID] = append(byTask[n.TaskID], n)
	}
	for id, ns := range byTask {
		tasks[index[id]].Notes = store.FormatTaskNotes(ns)
	}
	return nil
}

func (s *TaskStore) queryNotes(ctx context.Context, q queryer, where string, args ...any) ([]store.TaskNote, error) {
	rows, err := q.Query(ctx, `
		SELECT id, task_id, seq, actor, body, created_at
		FROM qm_core.task_notes `+where+` ORDER BY task_id, seq, id`, args...)
	if err != nil {
		return nil, mapPGError(err, "query task notes")
	}
	defer rows.Close()
	var out []store.TaskNote
	for rows.Next() {
		var n store.TaskNote
		if err := rows.Scan(&n.ID, &n.TaskID, &n.Seq, &n.Actor, &n.Body, &n.CreatedAt); err != nil {
			return nil, mapPGError(err, "scan task note")
		}
		n.CreatedAt = n.CreatedAt.UTC()
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err, "iterate task notes")
	}
	return out, nil
}

func requireID(id, what string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("%w: %s is required", store.ErrInvalidInput, what)
	}
	if !store.ValidTaskID(id) {
		return "", fmt.Errorf("%w: invalid %s %q", store.ErrInvalidInput, what, id)
	}
	return id, nil
}

// Get returns one task with labels, dependencies, and compatibility notes.
func (s *TaskStore) Get(ctx context.Context, id string) (store.Task, error) {
	id, err := requireID(id, "task id")
	if err != nil {
		return store.Task{}, err
	}
	tasks, err := s.queryTasks(ctx, s.db.pool, false, `SELECT `+taskColumns+` FROM qm_core.tasks t WHERE t.id = $1`, id)
	if err != nil {
		return store.Task{}, err
	}
	if len(tasks) == 0 {
		return store.Task{}, fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
	}
	return tasks[0], nil
}

// escapeLike escapes LIKE/ILIKE metacharacters with backslash.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

type sqlWhere struct {
	conds []string
	args  []any
}

// add appends cond, replacing every '?' with the placeholder for v.
func (w *sqlWhere) add(cond string, v any) {
	w.args = append(w.args, v)
	w.conds = append(w.conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(w.args))))
}

func (w *sqlWhere) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

// buildFilter translates filter (and an optional free-text query) into SQL,
// pushing the parent filter into the database via parent_id or a
// parent-child dependency edge.
func buildFilter(filter store.TaskFilter, query string) (*sqlWhere, error) {
	w := &sqlWhere{}
	var statuses []string
	for _, raw := range filter.Statuses {
		st := strings.TrimSpace(raw)
		if st == "" {
			continue
		}
		if !store.IsValidTaskStatus(st) {
			return nil, fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, st)
		}
		if !slices.Contains(statuses, st) {
			statuses = append(statuses, st)
		}
	}
	if len(statuses) > 0 {
		w.add(`t.status = ANY(?)`, statuses)
	} else if !filter.IncludeClosed {
		w.conds = append(w.conds, `t.status <> 'closed'`)
	}
	for _, raw := range filter.Labels {
		if l := strings.TrimSpace(raw); l != "" {
			w.add(`EXISTS (SELECT 1 FROM qm_core.task_labels l WHERE l.task_id = t.id AND l.label = ?)`, l)
		}
	}
	if a := strings.TrimSpace(filter.Assignee); a != "" {
		w.add(`t.assignee = ?`, a)
	}
	if p := strings.TrimSpace(filter.ParentID); p != "" {
		w.add(`(t.parent_id = ? OR EXISTS (
			SELECT 1 FROM qm_core.task_dependencies d
			WHERE d.task_id = t.id AND d.dep_type = 'parent-child' AND d.depends_on_task_id = ?))`, p)
	}
	for _, q := range []string{strings.TrimSpace(filter.Query), strings.TrimSpace(query)} {
		if q != "" {
			w.add(`(t.title ILIKE ? OR t.description ILIKE ? OR t.id ILIKE ?)`, "%"+escapeLike(q)+"%")
		}
	}
	if !filter.ClosedAfter.IsZero() {
		w.add(`t.closed_at > ?`, filter.ClosedAfter.UTC())
	}
	return w, nil
}

func limitSQL(limit int) string {
	if limit <= 0 {
		return ""
	}
	return " LIMIT " + strconv.Itoa(limit)
}

// List returns tasks matching filter, ordered by priority then newest first.
// Without Statuses or IncludeClosed it returns non-closed tasks only.
func (s *TaskStore) List(ctx context.Context, filter store.TaskFilter) ([]store.Task, error) {
	return s.search(ctx, "", filter)
}

func (s *TaskStore) search(ctx context.Context, query string, filter store.TaskFilter) ([]store.Task, error) {
	w, err := buildFilter(filter, query)
	if err != nil {
		return nil, err
	}
	sql := `SELECT ` + taskColumns + ` FROM qm_core.tasks t` + w.sql() +
		` ORDER BY t.priority ASC, t.created_at DESC, t.id ASC` + limitSQL(filter.Limit)
	return s.queryTasks(ctx, s.db.pool, filter.Brief, sql, w.args...)
}

// Active returns in_progress, needs_me, and blocked tasks.
func (s *TaskStore) Active(ctx context.Context) ([]store.Task, error) {
	return s.List(ctx, store.TaskFilter{Statuses: store.ActiveTaskStatuses})
}

// NonClosed returns every task visible on the live board.
func (s *TaskStore) NonClosed(ctx context.Context) ([]store.Task, error) {
	return s.List(ctx, store.TaskFilter{Statuses: store.NonClosedTaskStatuses})
}

// Next returns open tasks labelled next.
func (s *TaskStore) Next(ctx context.Context) ([]store.Task, error) {
	return s.List(ctx, store.TaskFilter{Statuses: []string{store.StatusOpen}, Labels: []string{store.LabelNext}})
}

// Ready returns unblocked open tasks from qm_core.ready_tasks.
func (s *TaskStore) Ready(ctx context.Context, limit int) ([]store.Task, error) {
	if limit <= 0 {
		limit = store.DefaultReadyTasksLimit
	}
	return s.queryTasks(ctx, s.db.pool, false, `SELECT `+taskColumns+` FROM qm_core.ready_tasks t
		ORDER BY t.priority ASC, t.created_at ASC, t.id ASC LIMIT $1`, limit)
}

// Search matches query against title, description, and ID. Without Statuses
// or IncludeClosed it searches non-closed tasks only.
func (s *TaskStore) Search(ctx context.Context, query string, filter store.TaskFilter) ([]store.Task, error) {
	return s.search(ctx, query, filter)
}

// ListChildren returns every child of parentID, including closed ones.
func (s *TaskStore) ListChildren(ctx context.Context, parentID string) ([]store.Task, error) {
	parentID, err := requireID(parentID, "parent task id")
	if err != nil {
		return nil, err
	}
	return s.List(ctx, store.TaskFilter{ParentID: parentID, IncludeClosed: true})
}

// ListNotes returns the task's normalized notes in sequence order.
func (s *TaskStore) ListNotes(ctx context.Context, taskID string) ([]store.TaskNote, error) {
	taskID, err := requireID(taskID, "task id")
	if err != nil {
		return nil, err
	}
	if _, err := s.taskStatus(ctx, s.db.pool, taskID); err != nil {
		return nil, err
	}
	return s.queryNotes(ctx, s.db.pool, `WHERE task_id = $1`, taskID)
}

// taskStatus returns the task's status, or ErrTaskNotFound.
func (s *TaskStore) taskStatus(ctx context.Context, q queryer, id string) (string, error) {
	var status string
	err := q.QueryRow(ctx, `SELECT status FROM qm_core.tasks WHERE id = $1`, id).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
	}
	if err != nil {
		return "", mapPGError(err, "read task status")
	}
	return status, nil
}

// ---------------------------------------------------------------------------
// ID generation (repo-prefixed immutable IDs)
// ---------------------------------------------------------------------------

// RepoKeyFromLabels returns the key of the first repo:<key> label, or "".
func RepoKeyFromLabels(labels []string) string {
	for _, l := range labels {
		if key, ok := strings.CutPrefix(strings.TrimSpace(l), repoLabelPrefix); ok && strings.TrimSpace(key) != "" {
			return strings.TrimSpace(key)
		}
	}
	return ""
}

func (s *TaskStore) shortID() (string, error) {
	out := make([]byte, 0, taskShortIDLen)
	buf := make([]byte, 16)
	limit := byte(256 - 256%len(shortIDAlphabet))
	for len(out) < taskShortIDLen {
		if _, err := io.ReadFull(s.rand, buf); err != nil {
			return "", fmt.Errorf("generate task id: %w", err)
		}
		for _, b := range buf {
			if b >= limit {
				continue
			}
			out = append(out, shortIDAlphabet[int(b)%len(shortIDAlphabet)])
			if len(out) == taskShortIDLen {
				break
			}
		}
	}
	return string(out), nil
}

// idPrefix picks the generated ID prefix: the caller's IDPrefix, else the
// task's repo key, else the configured defaultRepoKey, else
// FallbackTaskIDPrefix, all normalized.
func idPrefix(explicit, repoKey string) string {
	if p := store.NormalizeTaskIDPrefix(explicit); p != "" {
		return p
	}
	if p := store.NormalizeTaskIDPrefix(repoKey); p != "" {
		return p
	}
	return store.FallbackTaskIDPrefix
}

// nextChildID returns <parent>.<N> with N one past the highest numeric child suffix.
func nextChildID(ctx context.Context, q queryer, parent string) (string, error) {
	var n int64
	err := q.QueryRow(ctx, `
		SELECT COALESCE(MAX(substring(id FROM $2::int)::bigint), 0)
		FROM qm_core.tasks
		WHERE id LIKE $1 ESCAPE '\' AND substring(id FROM $2::int) ~ '^[0-9]{1,9}$'`,
		escapeLike(parent)+".%", len(parent)+2).Scan(&n)
	if err != nil {
		return "", mapPGError(err, "compute child task id")
	}
	return parent + "." + strconv.FormatInt(n+1, 10), nil
}

func cleanLabels(in []string) ([]string, error) {
	var out []string
	for _, raw := range in {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		if strings.ContainsAny(l, "\n\r\x00") {
			return nil, fmt.Errorf("%w: invalid label %q", store.ErrInvalidInput, l)
		}
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

// Create inserts a new open task under a generated immutable ID.
//
// A top-level task gets <prefix>-<short-id> where prefix is the normalized
// IDPrefix, else the repo:<key> label, else FallbackTaskIDPrefix. A child
// whose repo:<key> matches its parent's (or that names none, in which case it
// inherits the parent's repo label) gets the dotted <parent>.<N> form; a
// child naming a different repo gets its own <child-prefix>-<short-id> while
// parent_id still points at the parent. Collisions retry with a fresh ID.
func (s *TaskStore) Create(ctx context.Context, in store.TaskCreateInput) (store.Task, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return store.Task{}, fmt.Errorf("%w: task title is required", store.ErrInvalidInput)
	}
	if in.Priority < 0 || in.Priority > 4 {
		return store.Task{}, fmt.Errorf("%w: priority %d out of range [0, 4]", store.ErrInvalidInput, in.Priority)
	}
	issueType := strings.TrimSpace(in.Type)
	if issueType == "" {
		issueType = store.DefaultTaskIssueType
	}
	kind := strings.TrimSpace(in.TaskKind)
	if kind == "" {
		kind = store.TaskKindDefault
	}
	switch kind {
	case store.TaskKindDefault, store.TaskKindReviewHelper, store.TaskKindCouncilHelper:
	default:
		return store.Task{}, fmt.Errorf("%w: invalid task kind %q", store.ErrInvalidInput, kind)
	}
	labels, err := cleanLabels(in.Labels)
	if err != nil {
		return store.Task{}, err
	}
	explicit := strings.TrimSpace(in.ID)
	if explicit != "" && !store.ValidTaskID(explicit) {
		return store.Task{}, fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, explicit)
	}
	if explicit != "" && strings.TrimSpace(in.Parent) != "" {
		return store.Task{}, fmt.Errorf("%w: a child task takes no --id; its id names its parent", store.ErrInvalidInput)
	}
	parent := strings.TrimSpace(in.Parent)
	if parent != "" && !store.ValidTaskID(parent) {
		return store.Task{}, fmt.Errorf("%w: invalid parent task id %q", store.ErrInvalidInput, parent)
	}
	var blockedBy []string
	for _, raw := range in.BlockedBy {
		if dep := strings.TrimSpace(raw); dep != "" && !slices.Contains(blockedBy, dep) {
			blockedBy = append(blockedBy, dep)
		}
	}

	var id string
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		childRepo := RepoKeyFromLabels(labels)
		dotted := false
		if parent != "" {
			var parentLabels []string
			if _, err := s.taskStatus(ctx, tx, parent); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT label FROM qm_core.task_labels WHERE task_id = $1 ORDER BY label`, parent)
			if err != nil {
				return mapPGError(err, "read parent labels")
			}
			for rows.Next() {
				var l string
				if err := rows.Scan(&l); err != nil {
					rows.Close()
					return mapPGError(err, "scan parent label")
				}
				parentLabels = append(parentLabels, l)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return mapPGError(err, "iterate parent labels")
			}
			parentRepo := RepoKeyFromLabels(parentLabels)
			effParentRepo := parentRepo
			if effParentRepo == "" {
				effParentRepo = s.defaultRepoKey
			}
			switch {
			case childRepo == "":
				dotted = true
				if parentRepo != "" {
					labels = append(labels, repoLabelPrefix+parentRepo)
				}
			case childRepo == parentRepo || childRepo == effParentRepo:
				dotted = true
			}
		}
		if dotted {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('qm_task_children:' || $1, 0))`, parent); err != nil {
				return mapPGError(err, "lock parent task children")
			}
		}

		for attempt := 0; ; attempt++ {
			if attempt >= taskIDAttempts {
				return fmt.Errorf("%w: could not allocate a unique task id after %d attempts", store.ErrConflict, taskIDAttempts)
			}
			var cand string
			if explicit != "" {
				cand = explicit
			} else if dotted {
				cand, err = nextChildID(ctx, tx, parent)
			} else {
				var short string
				short, err = s.shortID()
				repoForPrefix := childRepo
				if repoForPrefix == "" {
					repoForPrefix = s.defaultRepoKey
				}
				cand = idPrefix(in.IDPrefix, repoForPrefix) + "-" + short
			}
			if err != nil {
				return err
			}
			if !store.ValidTaskID(cand) {
				return fmt.Errorf("%w: generated task id %q is invalid", store.ErrInvalidInput, cand)
			}
			ok, err := s.insertTask(ctx, tx, cand, title, issueType, kind, parent, in)
			if err != nil {
				return err
			}
			if !ok && explicit != "" {
				return fmt.Errorf("%w: task %s already exists", store.ErrConflict, explicit)
			}
			if ok {
				id = cand
				break
			}
		}

		for _, l := range labels {
			if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, $2) ON CONFLICT DO NOTHING`, id, l); err != nil {
				return mapPGError(err, "insert task label")
			}
		}
		if parent != "" {
			if err := insertDep(ctx, tx, id, parent, store.DepParentChild); err != nil {
				return err
			}
		}
		for _, dep := range blockedBy {
			if err := insertDep(ctx, tx, id, dep, store.DepBlocks); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return store.Task{}, err
	}
	return s.Get(ctx, id)
}

// insertTask inserts one task row inside a savepoint, reporting false on a
// primary-key collision so the caller can retry with a fresh ID.
func (s *TaskStore) insertTask(ctx context.Context, tx pgx.Tx, id, title, issueType, kind, parent string, in store.TaskCreateInput) (bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, mapPGError(err, "begin task insert savepoint")
	}
	var parentArg any
	if parent != "" {
		parentArg = parent
	}
	var deferArg any
	if in.DeferUntil != nil && !in.DeferUntil.IsZero() {
		deferArg = in.DeferUntil.UTC()
	}
	cols := `id, title, description, design, acceptance_criteria, status, priority, issue_type, assignee, parent_id, defer_until`
	vals := `$1, $2, $3, $4, $5, 'open', $6, $7, $8, $9, $10`
	args := []any{id, title, in.Description, in.Design, in.AcceptanceCriteria, in.Priority, issueType, strings.TrimSpace(in.Assignee), parentArg, deferArg}
	if kind != store.TaskKindDefault {
		// Only qm_app creates helpers, so a worker's insert never names task_kind.
		cols += `, task_kind`
		vals += `, $11`
		args = append(args, kind)
	}
	_, err = sp.Exec(ctx, `INSERT INTO qm_core.tasks (`+cols+`) VALUES (`+vals+`)`, args...)
	if err != nil {
		_ = sp.Rollback(ctx)
		if isUniqueViolation(err, "tasks_pkey") {
			return false, nil
		}
		return false, mapPGError(err, "insert task")
	}
	if err := sp.Commit(ctx); err != nil {
		return false, mapPGError(err, "release task insert savepoint")
	}
	return true, nil
}

// insertDep inserts one dependency edge; a target prefixed with
// ExternalDepPrefix is stored as an external reference.
func insertDep(ctx context.Context, tx pgx.Tx, taskID, dependsOn, depType string) error {
	if dependsOn == taskID {
		return fmt.Errorf("%w: task %s cannot depend on itself", store.ErrInvalidInput, taskID)
	}
	var err error
	if strings.HasPrefix(dependsOn, ExternalDepPrefix) {
		_, err = tx.Exec(ctx, `INSERT INTO qm_core.task_dependencies (task_id, depends_on_external, dep_type)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, taskID, dependsOn, depType)
	} else {
		if !store.ValidTaskID(dependsOn) {
			return fmt.Errorf("%w: invalid dependency target %q", store.ErrInvalidInput, dependsOn)
		}
		if depType == store.DepBlocks {
			var cycle bool
			if err := tx.QueryRow(ctx, `
				WITH RECURSIVE reach(id) AS (
					SELECT depends_on_task_id FROM qm_core.task_dependencies
					WHERE task_id = $1 AND dep_type = 'blocks' AND depends_on_task_id IS NOT NULL
					UNION
					SELECT d.depends_on_task_id FROM qm_core.task_dependencies d
					JOIN reach r ON d.task_id = r.id
					WHERE d.dep_type = 'blocks' AND d.depends_on_task_id IS NOT NULL
				)
				SELECT EXISTS (SELECT 1 FROM reach WHERE id = $2)`, dependsOn, taskID).Scan(&cycle); err != nil {
				return mapPGError(err, "check dependency cycle")
			}
			if cycle {
				return fmt.Errorf("%w: %s blocking %s would create a dependency cycle", store.ErrInvalidInput, dependsOn, taskID)
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, taskID, dependsOn, depType)
	}
	return mapPGError(err, "insert task dependency")
}

// touch bumps updated_at on a non-closed task; a closed task is left as is.
func touch(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE qm_core.tasks SET updated_at = now() WHERE id = $1 AND status <> 'closed'`, id)
	return mapPGError(err, "touch task")
}

// explainNoUpdate turns a zero-row UPDATE into ErrTaskNotFound or
// ErrInvalidTransition for a closed task.
func (s *TaskStore) explainNoUpdate(ctx context.Context, q queryer, id string) error {
	status, err := s.taskStatus(ctx, q, id)
	if err != nil {
		return err
	}
	if status == store.StatusClosed {
		return fmt.Errorf("%w: task %s is closed; reopen it first", store.ErrInvalidTransition, id)
	}
	return fmt.Errorf("%w: task %s was not updated", store.ErrConflict, id)
}

// Update applies partial updates to a non-closed task.
func (s *TaskStore) Update(ctx context.Context, id string, in store.TaskUpdateInput) (store.Task, error) {
	id, err := requireID(id, "task id")
	if err != nil {
		return store.Task{}, err
	}
	var (
		sets []string
		args = []any{id}
	)
	set := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, col+" = $"+strconv.Itoa(len(args)))
	}
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" {
			return store.Task{}, fmt.Errorf("%w: task title cannot be empty", store.ErrInvalidInput)
		}
		set("title", t)
	}
	if in.Description != nil {
		set("description", *in.Description)
	}
	if in.Design != nil {
		set("design", *in.Design)
	}
	if in.AcceptanceCriteria != nil {
		set("acceptance_criteria", *in.AcceptanceCriteria)
	}
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if st == store.StatusClosed {
			return store.Task{}, store.ErrCloseRequiresAuthority
		}
		if !store.IsValidTaskStatus(st) {
			return store.Task{}, fmt.Errorf("%w: invalid task status %q", store.ErrInvalidInput, st)
		}
		set("status", st)
	}
	if in.Priority != nil {
		if *in.Priority < 0 || *in.Priority > 4 {
			return store.Task{}, fmt.Errorf("%w: priority %d out of range [0, 4]", store.ErrInvalidInput, *in.Priority)
		}
		set("priority", *in.Priority)
	}
	if in.Type != nil {
		t := strings.TrimSpace(*in.Type)
		if t == "" {
			return store.Task{}, fmt.Errorf("%w: issue type cannot be empty", store.ErrInvalidInput)
		}
		set("issue_type", t)
	}
	if in.Assignee != nil {
		set("assignee", strings.TrimSpace(*in.Assignee))
	}
	var newParent *string
	if in.Parent != nil {
		p := strings.TrimSpace(*in.Parent)
		if p == id {
			return store.Task{}, fmt.Errorf("%w: task %s cannot be its own parent", store.ErrInvalidInput, id)
		}
		if p != "" && !store.ValidTaskID(p) {
			return store.Task{}, fmt.Errorf("%w: invalid parent task id %q", store.ErrInvalidInput, p)
		}
		newParent = &p
		if p == "" {
			set("parent_id", nil)
		} else {
			set("parent_id", p)
		}
	}
	if in.ClearDefer {
		set("defer_until", nil)
	} else if in.DeferUntil != nil && !in.DeferUntil.IsZero() {
		set("defer_until", in.DeferUntil.UTC())
	}
	if in.Pinned != nil {
		set("pinned", *in.Pinned)
	}
	if len(sets) == 0 {
		return s.Get(ctx, id)
	}
	sets = append(sets, "updated_at = now()")
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks SET `+strings.Join(sets, ", ")+` WHERE id = $1 AND status <> 'closed'`, args...)
		if err != nil {
			return mapPGError(err, "update task")
		}
		if tag.RowsAffected() == 0 {
			return s.explainNoUpdate(ctx, tx, id)
		}
		if newParent != nil {
			if _, err := tx.Exec(ctx, `DELETE FROM qm_core.task_dependencies WHERE task_id = $1 AND dep_type = 'parent-child'`, id); err != nil {
				return mapPGError(err, "clear parent edge")
			}
			if *newParent != "" {
				if err := insertDep(ctx, tx, id, *newParent, store.DepParentChild); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return store.Task{}, err
	}
	return s.Get(ctx, id)
}

func (s *TaskStore) actorOr(actor string) string {
	if a := strings.TrimSpace(actor); a != "" {
		return a
	}
	return s.actor
}

// Claim assigns a non-closed task to actor and moves it to in_progress. It
// fails with ErrConflict when someone else already holds the task.
func (s *TaskStore) Claim(ctx context.Context, id, actor string) error {
	id, err := requireID(id, "task id")
	if err != nil {
		return err
	}
	actor = s.actorOr(actor)
	if actor == "" {
		return fmt.Errorf("%w: claim requires an actor", store.ErrInvalidInput)
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks
			SET assignee = $2, status = 'in_progress', updated_at = now()
			WHERE id = $1 AND status <> 'closed' AND (assignee = '' OR assignee = $2)`, id, actor)
		if err != nil {
			return mapPGError(err, "claim task")
		}
		if tag.RowsAffected() > 0 {
			return nil
		}
		var status, assignee string
		err = tx.QueryRow(ctx, `SELECT status, assignee FROM qm_core.tasks WHERE id = $1`, id).Scan(&status, &assignee)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", store.ErrTaskNotFound, id)
		}
		if err != nil {
			return mapPGError(err, "read task")
		}
		if status == store.StatusClosed {
			return fmt.Errorf("%w: task %s is closed", store.ErrInvalidTransition, id)
		}
		return fmt.Errorf("%w: task %s is already claimed by %s", store.ErrConflict, id, assignee)
	})
}

// Unclaim clears the assignee and returns the task to open.
func (s *TaskStore) Unclaim(ctx context.Context, id string) error {
	id, err := requireID(id, "task id")
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks SET assignee = '', status = 'open', updated_at = now()
			WHERE id = $1 AND status <> 'closed'`, id)
		if err != nil {
			return mapPGError(err, "unclaim task")
		}
		if tag.RowsAffected() == 0 {
			return s.explainNoUpdate(ctx, tx, id)
		}
		return nil
	})
}

// CommitQuestionAnswer records an answer and resumes exactly the needs_me
// task snapshot reviewed by the caller. Keep AddNote's advisory-lock order;
// status changes contend on the task row and note appends on the advisory lock.
func (s *TaskStore) CommitQuestionAnswer(ctx context.Context, id string, updatedAt time.Time, expectedNotes, actor, note string) error {
	if updatedAt.IsZero() || note == "" {
		return store.ErrInvalidInput
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('qm_task_notes:' || $1, 0))`, id); err != nil {
			return mapPGError(err, "lock question notes")
		}
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks SET status = 'in_progress', updated_at = now()
			WHERE id = $1 AND status = 'needs_me' AND updated_at = $2`, id, updatedAt)
		if err != nil {
			return mapPGError(err, "guard question transition")
		}
		if tag.RowsAffected() != 1 {
			return store.ErrConflict
		}
		notes, err := s.queryNotes(ctx, tx, "WHERE task_id = $1", id)
		if err != nil {
			return err
		}
		if store.FormatTaskNotes(notes) != expectedNotes {
			return store.ErrConflict
		}
		_, err = s.addNoteTx(ctx, tx, id, s.actorOr(actor), note)
		return err
	})
}

// SetStatus moves a non-closed task to a non-closed status; closing goes
// through Close.
func (s *TaskStore) SetStatus(ctx context.Context, id, status string) error {
	status = strings.TrimSpace(status)
	if status == store.StatusClosed {
		return store.ErrCloseRequiresAuthority
	}
	_, err := s.Update(ctx, id, store.TaskUpdateInput{Status: &status})
	return err
}

// Close closes a task: status closed, closed_at now, close_reason and one
// more close admission, plus a "Closed: <reason>" note when reason is not
// blank. Closing an already closed task fails with ErrInvalidTransition.
func (s *TaskStore) Close(ctx context.Context, id, actor, reason string) error {
	id, err := requireID(id, "task id")
	if err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	return s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'closed', closed_at = now(), close_reason = $2,
			    close_admissions = close_admissions + 1, updated_at = now()
			WHERE id = $1 AND status <> 'closed'`, id, reason)
		if err != nil {
			return mapPGError(err, "close task")
		}
		if tag.RowsAffected() == 0 {
			status, err := s.taskStatus(ctx, tx, id)
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: task %s is already %s", store.ErrInvalidTransition, id, status)
		}
		if reason != "" {
			if _, err := s.addNoteTx(ctx, tx, id, s.actorOr(actor), "Closed: "+reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// CloseIfUntouched closes id like Close, but only while it is still in
// status and its updated_at is still updatedAt: a task touched, or moved,
// since the caller read it fails with ErrConflict and stays as it is.
// Backlog expiry closes this way, so a note added between its re-read and
// its close keeps the task.
func (s *TaskStore) CloseIfUntouched(ctx context.Context, id, status string, updatedAt time.Time, actor, reason string) error {
	id, err := requireID(id, "task id")
	if err != nil {
		return err
	}
	if updatedAt.IsZero() || status == "" || status == store.StatusClosed {
		return fmt.Errorf("%w: a guarded close needs the status and updated_at it read", store.ErrInvalidInput)
	}
	reason = strings.TrimSpace(reason)
	return s.withTx(ctx, func(tx pgx.Tx) error {
		// The notes lock first, as AddNote takes it: a note being appended
		// either lands before this read and conflicts, or waits and lands on
		// a closed task.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('qm_task_notes:' || $1, 0))`, id); err != nil {
			return mapPGError(err, "lock task notes")
		}
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'closed', closed_at = now(), close_reason = $4,
			    close_admissions = close_admissions + 1, updated_at = now()
			WHERE id = $1 AND status = $2 AND updated_at = $3
			  AND NOT EXISTS (
			    SELECT 1 FROM qm_core.task_snoozes s
			    WHERE s.task_id = qm_core.tasks.id
			      AND s.until_at > now()
			      AND (s.task_updated_at IS NULL OR qm_core.tasks.updated_at <= s.task_updated_at)
			      AND (s.task_updated_at IS NOT NULL OR s.created_at IS NULL OR qm_core.tasks.updated_at <= s.created_at)
			  )`, id, status, updatedAt, reason)
		if err != nil {
			return mapPGError(err, "close untouched task")
		}
		if tag.RowsAffected() == 0 {
			if _, err := s.taskStatus(ctx, tx, id); err != nil {
				return err
			}
			return fmt.Errorf("%w: task %s changed since it was read", store.ErrConflict, id)
		}
		if reason != "" {
			if _, err := s.addNoteTx(ctx, tx, id, s.actorOr(actor), "Closed: "+reason); err != nil {
				return err
			}
		}
		return nil
	})
}

// Reopen returns a closed task to open, clearing its close fields and starting
// a new incarnation.
func (s *TaskStore) Reopen(ctx context.Context, id, actor, reason string) error {
	id, err := requireID(id, "task id")
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE qm_core.tasks
			SET status = 'open', closed_at = NULL, close_reason = '', last_close_eval_state = '',
			    incarnation = incarnation + 1, updated_at = now()
			WHERE id = $1 AND status = 'closed'`, id)
		if err != nil {
			return mapPGError(err, "reopen task")
		}
		if tag.RowsAffected() == 0 {
			status, err := s.taskStatus(ctx, tx, id)
			if err != nil {
				return err
			}
			return fmt.Errorf("%w: task %s is %s, not closed", store.ErrInvalidTransition, id, status)
		}
		if r := strings.TrimSpace(reason); r != "" {
			if _, err := s.addNoteTx(ctx, tx, id, s.actorOr(actor), "Reopened: "+r); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddNote appends one normalized note. Appenders serialize per task with a
// transaction-scoped advisory lock, take MAX(seq)+1, and bump updated_at.
func (s *TaskStore) AddNote(ctx context.Context, taskID, actor, body string) (store.TaskNote, error) {
	taskID, err := requireID(taskID, "task id")
	if err != nil {
		return store.TaskNote{}, err
	}
	if strings.TrimSpace(body) == "" {
		return store.TaskNote{}, fmt.Errorf("%w: note body is required", store.ErrInvalidInput)
	}
	if strings.ContainsRune(body, 0) {
		return store.TaskNote{}, fmt.Errorf("%w: note body contains NUL", store.ErrInvalidInput)
	}
	var note store.TaskNote
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		note, err = s.addNoteTx(ctx, tx, taskID, s.actorOr(actor), body)
		return err
	})
	return note, err
}

func (s *TaskStore) addNoteTx(ctx context.Context, tx pgx.Tx, taskID, actor, body string) (store.TaskNote, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('qm_task_notes:' || $1, 0))`, taskID); err != nil {
		return store.TaskNote{}, mapPGError(err, "lock task notes")
	}
	if _, err := s.taskStatus(ctx, tx, taskID); err != nil {
		return store.TaskNote{}, err
	}
	if err := touch(ctx, tx, taskID); err != nil {
		return store.TaskNote{}, err
	}
	n := store.TaskNote{TaskID: taskID, Actor: actor, Body: body}
	err := tx.QueryRow(ctx, `
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body)
		SELECT $1, COALESCE(MAX(seq), 0) + 1, $2, $3 FROM qm_core.task_notes WHERE task_id = $1
		RETURNING id, seq, created_at`, taskID, actor, body).Scan(&n.ID, &n.Seq, &n.CreatedAt)
	if err != nil {
		return store.TaskNote{}, mapPGError(err, "insert task note")
	}
	n.CreatedAt = n.CreatedAt.UTC()
	return n, nil
}

// SetLabel adds (on) or removes a label.
func (s *TaskStore) SetLabel(ctx context.Context, taskID, label string, on bool) error {
	taskID, err := requireID(taskID, "task id")
	if err != nil {
		return err
	}
	labels, err := cleanLabels([]string{label})
	if err != nil {
		return err
	}
	if len(labels) == 0 {
		return fmt.Errorf("%w: label is required", store.ErrInvalidInput)
	}
	label = labels[0]
	return s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := s.taskStatus(ctx, tx, taskID); err != nil {
			return err
		}
		if on {
			if _, err := tx.Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES ($1, $2) ON CONFLICT DO NOTHING`, taskID, label); err != nil {
				return mapPGError(err, "add task label")
			}
		} else if _, err := tx.Exec(ctx, `DELETE FROM qm_core.task_labels WHERE task_id = $1 AND label = $2`, taskID, label); err != nil {
			return mapPGError(err, "remove task label")
		}
		return touch(ctx, tx, taskID)
	})
}

// AddDep adds a dependency edge (blocks by default). A target prefixed with
// "external:" is stored as an external reference; blocks edges refuse cycles.
func (s *TaskStore) AddDep(ctx context.Context, taskID, dependsOn, depType string) error {
	taskID, err := requireID(taskID, "task id")
	if err != nil {
		return err
	}
	dependsOn = strings.TrimSpace(dependsOn)
	if dependsOn == "" {
		return fmt.Errorf("%w: dependency target is required", store.ErrInvalidInput)
	}
	depType = strings.TrimSpace(depType)
	if depType == "" {
		depType = store.DepBlocks
	}
	if !store.IsValidDepType(depType) {
		return fmt.Errorf("%w: invalid dependency type %q", store.ErrInvalidInput, depType)
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := s.taskStatus(ctx, tx, taskID); err != nil {
			return err
		}
		if err := insertDep(ctx, tx, taskID, dependsOn, depType); err != nil {
			return err
		}
		return touch(ctx, tx, taskID)
	})
}

// RemoveDep removes the edge of depType (every type when empty).
func (s *TaskStore) RemoveDep(ctx context.Context, taskID, dependsOn, depType string) error {
	taskID, err := requireID(taskID, "task id")
	if err != nil {
		return err
	}
	dependsOn = strings.TrimSpace(dependsOn)
	depType = strings.TrimSpace(depType)
	if dependsOn == "" {
		return fmt.Errorf("%w: dependency target is required", store.ErrInvalidInput)
	}
	if depType != "" && !store.IsValidDepType(depType) {
		return fmt.Errorf("%w: invalid dependency type %q", store.ErrInvalidInput, depType)
	}
	return s.withTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM qm_core.task_dependencies
			WHERE task_id = $1
			  AND (depends_on_task_id = $2 OR depends_on_external = $2)
			  AND ($3 = '' OR dep_type = $3)`, taskID, dependsOn, depType)
		if err != nil {
			return mapPGError(err, "remove task dependency")
		}
		if tag.RowsAffected() == 0 {
			if _, err := s.taskStatus(ctx, tx, taskID); err != nil {
				return err
			}
			return fmt.Errorf("dependency %s -> %s: %w", taskID, dependsOn, store.ErrNotFound)
		}
		return touch(ctx, tx, taskID)
	})
}

// ---------------------------------------------------------------------------
// Memories
// ---------------------------------------------------------------------------

// RecallMemory returns the value stored under key.
func (s *TaskStore) RecallMemory(ctx context.Context, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	var v string
	err := s.db.pool.QueryRow(ctx, `SELECT value FROM qm_core.memories WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
	}
	if err != nil {
		return "", mapPGError(err, "recall memory")
	}
	return v, nil
}

// RememberMemory upserts key = value.
func (s *TaskStore) RememberMemory(ctx context.Context, key, value, actor string) error {
	key = strings.TrimSpace(key)
	value = strings.TrimSpace(value)
	if key == "" {
		return fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	if value == "" {
		return fmt.Errorf("%w: memory value is required", store.ErrInvalidInput)
	}
	_, err := s.db.pool.Exec(ctx, `
		INSERT INTO qm_core.memories (key, value, updated_by) VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE
		SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		key, value, s.actorOr(actor))
	return mapPGError(err, "remember memory")
}

// ListMemories returns every memory ordered by key.
func (s *TaskStore) ListMemories(ctx context.Context) ([]store.Memory, error) {
	rows, err := s.db.pool.Query(ctx, `SELECT key, value, updated_by, created_at, updated_at FROM qm_core.memories ORDER BY key`)
	if err != nil {
		return nil, mapPGError(err, "list memories")
	}
	defer rows.Close()
	var out []store.Memory
	for rows.Next() {
		var m store.Memory
		if err := rows.Scan(&m.Key, &m.Value, &m.UpdatedBy, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, mapPGError(err, "scan memory")
		}
		m.CreatedAt, m.UpdatedAt = m.CreatedAt.UTC(), m.UpdatedAt.UTC()
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err, "iterate memories")
	}
	return out, nil
}

// DeleteMemory removes key.
func (s *TaskStore) DeleteMemory(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("%w: memory key is required", store.ErrInvalidInput)
	}
	tag, err := s.db.pool.Exec(ctx, `DELETE FROM qm_core.memories WHERE key = $1`, key)
	if err != nil {
		return mapPGError(err, "delete memory")
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s", store.ErrMemoryNotFound, key)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Memory proposals
//
// A proposal is a lesson waiting on the operator, in its own table so that
// no reader of memories can mistake it for one. Deduplication is the
// caller's: it has the memories and the proposals in hand and can say which
// one a new lesson repeats.

const memoryProposalColumns = `id, key, value, reason, status, proposed_by, created_at, resolved_at, resolved_by`

func scanMemoryProposal(row rowScanner) (store.MemoryProposal, error) {
	var p store.MemoryProposal
	var resolved *time.Time
	if err := row.Scan(&p.ID, &p.Key, &p.Value, &p.Reason, &p.Status, &p.ProposedBy, &p.CreatedAt, &resolved, &p.ResolvedBy); err != nil {
		return p, err
	}
	p.CreatedAt = p.CreatedAt.UTC()
	if resolved != nil {
		p.ResolvedAt = resolved.UTC()
	}
	return p, nil
}

// ProposeMemory records p as pending under a generated ID and returns it as
// stored. It writes no memory.
func (s *TaskStore) ProposeMemory(ctx context.Context, p store.MemoryProposal) (store.MemoryProposal, error) {
	p.Key, p.Value, p.Reason = strings.TrimSpace(p.Key), strings.TrimSpace(p.Value), strings.TrimSpace(p.Reason)
	if p.Key == "" || p.Value == "" {
		return p, fmt.Errorf("%w: a memory proposal needs a key and a value", store.ErrInvalidInput)
	}
	for range taskIDAttempts {
		a, err := s.shortID()
		if err != nil {
			return p, err
		}
		b, err := s.shortID()
		if err != nil {
			return p, err
		}
		p.ID = "mp-" + a + b
		stored, err := scanMemoryProposal(s.db.pool.QueryRow(ctx, `
			INSERT INTO qm_core.memory_proposals (id, key, value, reason, proposed_by)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO NOTHING
			RETURNING `+memoryProposalColumns,
			p.ID, p.Key, p.Value, p.Reason, s.actorOr(p.ProposedBy)))
		if errors.Is(err, pgx.ErrNoRows) {
			continue // the ID was taken: draw another
		}
		if err != nil {
			return p, mapPGError(err, "propose memory")
		}
		return stored, nil
	}
	return p, fmt.Errorf("%w: could not draw a free memory proposal id", store.ErrConflict)
}

// ListMemoryProposals returns proposals newest first.
func (s *TaskStore) ListMemoryProposals(ctx context.Context, status string, limit int) ([]store.MemoryProposal, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.pool.Query(ctx, `
		SELECT `+memoryProposalColumns+` FROM qm_core.memory_proposals
		 WHERE ($1 = '' OR status = $1)
		 ORDER BY created_at DESC, id DESC
		 LIMIT $2`, strings.TrimSpace(status), limit)
	if err != nil {
		return nil, mapPGError(err, "list memory proposals")
	}
	defer rows.Close()
	var out []store.MemoryProposal
	for rows.Next() {
		p, err := scanMemoryProposal(rows)
		if err != nil {
			return nil, mapPGError(err, "scan memory proposal")
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, mapPGError(err, "iterate memory proposals")
	}
	return out, nil
}

// ResolveMemoryProposal accepts or drops a pending proposal. The row is
// locked for the transaction, so two accepts cannot both write, and the
// memory lands in the same transaction that marks the proposal accepted.
func (s *TaskStore) ResolveMemoryProposal(ctx context.Context, id string, accept bool, by string) (store.MemoryProposal, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return store.MemoryProposal{}, fmt.Errorf("%w: memory proposal id is required", store.ErrInvalidInput)
	}
	status := store.MemoryProposalDropped
	if accept {
		status = store.MemoryProposalAccepted
	}
	var out store.MemoryProposal
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		p, err := scanMemoryProposal(tx.QueryRow(ctx,
			`SELECT `+memoryProposalColumns+` FROM qm_core.memory_proposals WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", store.ErrProposalNotFound, id)
		}
		if err != nil {
			return mapPGError(err, "read memory proposal")
		}
		if p.Status != store.MemoryProposalPending {
			return fmt.Errorf("%w: %s was already %s", store.ErrInvalidTransition, id, p.Status)
		}
		if accept {
			if _, err := tx.Exec(ctx, `
				INSERT INTO qm_core.memories (key, value, updated_by) VALUES ($1, $2, $3)
				ON CONFLICT (key) DO UPDATE
				SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = now()`,
				p.Key, p.Value, s.actorOr(by)); err != nil {
				return mapPGError(err, "accept memory proposal")
			}
		}
		out, err = scanMemoryProposal(tx.QueryRow(ctx, `
			UPDATE qm_core.memory_proposals
			   SET status = $2, resolved_at = now(), resolved_by = $3
			 WHERE id = $1
			RETURNING `+memoryProposalColumns, id, status, s.actorOr(by)))
		if err != nil {
			return mapPGError(err, "resolve memory proposal")
		}
		return nil
	})
	return out, err
}
