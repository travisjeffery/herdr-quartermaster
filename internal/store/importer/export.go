package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// ExportLegacy exports post-cutover (or --since / --all) task, note, label,
// dependency, and memory deltas from PostgreSQL into opts.OutDir as canonical
// JSONL files plus a human-inspectable, shell-quoted bd replay script and
// SHA-256 manifest. It runs in a single REPEATABLE READ READ ONLY transaction
// and never mutates PostgreSQL.
func ExportLegacy(ctx context.Context, db *postgres.DB, opts ExportOptions) (ExportReport, error) {
	if db == nil || db.Pool() == nil {
		return ExportReport{}, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		return ExportReport{}, fmt.Errorf("%w: --out directory is required", store.ErrInvalidInput)
	}
	outDir = filepath.Clean(outDir)
	if pgData := db.Durability().DataDirectory; pgData != "" && pathWithinDir(outDir, pgData) {
		return ExportReport{}, fmt.Errorf("%w: export directory %s must live outside PGDATA %s", store.ErrInvalidInput, outDir, pgData)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	exportedAt := normTime(nowFn())

	tx, err := db.Pool().BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return ExportReport{}, fmt.Errorf("%w: begin export tx: %v", store.ErrUnavailable, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	rep := ExportReport{
		OutDir:     outDir,
		ExportedAt: exportedAt,
	}

	// Read store identity if present.
	var instID, lineage string
	var epoch int64
	if err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage, schema_epoch FROM qm_core.store_identity WHERE id = 1`).
		Scan(&instID, &lineage, &epoch); err == nil {
		rep.InstallationID = instID
		rep.HistoryLineage = lineage
		rep.SchemaEpoch = epoch
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return ExportReport{}, fmt.Errorf("read store_identity: %w", err)
	}

	// Determine cutoff timestamp.
	// Explicit --since is inclusive (>=); the automatic latest_import_run cutoff
	// advances by 1 microsecond (PostgreSQL TIMESTAMPTZ resolution) so rows
	// imported or normalized at the import timestamp itself are not spuriously
	// re-exported as post-cutover deltas.
	var cutoff *time.Time
	switch {
	case opts.All:
		rep.SinceSource = "all"
	case !opts.Since.IsZero():
		t := normTime(opts.Since)
		cutoff = &t
		rep.Since = &t
		rep.SinceSource = "flag"
	default:
		var completedAt *time.Time
		err := tx.QueryRow(ctx, `
			SELECT completed_at FROM qm_core.store_import_runs
			WHERE verified AND completed_at IS NOT NULL
			ORDER BY id DESC LIMIT 1`).Scan(&completedAt)
		if err == nil && completedAt != nil && !completedAt.IsZero() {
			t := normTime(*completedAt)
			after := t.Add(time.Microsecond)
			cutoff = &after
			rep.Since = &t
			rep.SinceSource = "latest_import_run"
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ExportReport{}, fmt.Errorf("query latest import run: %w", err)
		} else {
			rep.SinceSource = "all"
		}
	}

	tasks, notes, memories, labelCount, depCount, closedIDs, err := loadExportDeltaTx(ctx, tx, cutoff)
	if err != nil {
		return ExportReport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ExportReport{}, fmt.Errorf("close export read tx: %w", err)
	}

	tasks = orderExportTasksParentFirst(tasks)

	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return ExportReport{}, fmt.Errorf("create export dir %s: %w", outDir, err)
	}
	if err := os.Chmod(outDir, 0o700); err != nil {
		return ExportReport{}, fmt.Errorf("chmod export dir %s: %w", outDir, err)
	}

	tasksBytes, err := encodeJSONL(tasks)
	if err != nil {
		return ExportReport{}, fmt.Errorf("encode tasks.jsonl: %w", err)
	}
	notesBytes, err := encodeJSONL(notes)
	if err != nil {
		return ExportReport{}, fmt.Errorf("encode notes.jsonl: %w", err)
	}
	memBytes, err := encodeJSONL(memories)
	if err != nil {
		return ExportReport{}, fmt.Errorf("encode memories.jsonl: %w", err)
	}
	replayBytes := renderLegacyReplayScript(rep, tasks, notes, memories)

	files := []struct {
		name string
		data []byte
		perm os.FileMode
	}{
		{"tasks.jsonl", tasksBytes, 0o600},
		{"notes.jsonl", notesBytes, 0o600},
		{"memories.jsonl", memBytes, 0o600},
		{"replay.sh", replayBytes, 0o600},
	}
	for _, f := range files {
		if err := writeAtomicPrivateFile(filepath.Join(outDir, f.name), f.data, f.perm); err != nil {
			return ExportReport{}, fmt.Errorf("write %s: %w", f.name, err)
		}
		rep.Files = append(rep.Files, ExportFileDigest{
			Name:   f.name,
			Bytes:  int64(len(f.data)),
			SHA256: store.SHA256Hex(f.data),
		})
	}

	rep.OK = true
	rep.TaskCount = len(tasks)
	rep.NoteCount = len(notes)
	rep.LabelCount = labelCount
	rep.DepCount = depCount
	rep.MemoryCount = len(memories)
	rep.ClosedTasks = closedIDs

	manifestBytes, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return ExportReport{}, fmt.Errorf("marshal manifest.json: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := writeAtomicPrivateFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0o600); err != nil {
		return ExportReport{}, fmt.Errorf("write manifest.json: %w", err)
	}
	return rep, nil
}

func loadExportDeltaTx(ctx context.Context, tx pgx.Tx, cutoff *time.Time) (
	tasks []ExportedTask,
	notes []store.TaskNote,
	memories []store.Memory,
	labelCount int,
	depCount int,
	closedIDs []string,
	err error,
) {
	// Tasks created, updated, closed, or gaining notes/labels/deps at/after cutoff.
	rows, err := tx.Query(ctx, `
		SELECT t.id, t.title, t.description, t.design, t.acceptance_criteria, t.status,
			t.priority, t.issue_type, t.assignee, COALESCE(t.parent_id, ''), t.defer_until,
			t.pinned, t.close_reason, t.closed_at, t.created_at, t.updated_at
		FROM qm_core.tasks t
		WHERE ($1::timestamptz IS NULL
			OR t.created_at >= $1
			OR t.updated_at >= $1
			OR (t.closed_at IS NOT NULL AND t.closed_at >= $1)
			OR EXISTS (SELECT 1 FROM qm_core.task_notes n WHERE n.task_id = t.id AND n.created_at >= $1)
			OR EXISTS (SELECT 1 FROM qm_core.task_labels l WHERE l.task_id = t.id AND l.created_at >= $1)
			OR EXISTS (SELECT 1 FROM qm_core.task_dependencies d WHERE d.task_id = t.id AND d.created_at >= $1))
		ORDER BY t.id ASC`, cutoff)
	if err != nil {
		return nil, nil, nil, 0, 0, nil, fmt.Errorf("query export tasks: %w", err)
	}
	defer rows.Close()

	idxByID := map[string]int{}
	for rows.Next() {
		var et ExportedTask
		var deferUntil, closedAt *time.Time
		if err := rows.Scan(&et.ID, &et.Title, &et.Description, &et.Design, &et.AcceptanceCriteria,
			&et.Status, &et.Priority, &et.Type, &et.Assignee, &et.Parent, &deferUntil,
			&et.Pinned, &et.CloseReason, &closedAt, &et.CreatedAt, &et.UpdatedAt); err != nil {
			return nil, nil, nil, 0, 0, nil, fmt.Errorf("scan export task: %w", err)
		}
		et.DeferUntil = normTimePtr(deferUntil)
		et.ClosedAt = normTimePtr(closedAt)
		et.CreatedAt = normTime(et.CreatedAt)
		et.UpdatedAt = normTime(et.UpdatedAt)
		if et.Status == store.StatusClosed {
			closedIDs = append(closedIDs, et.ID)
		}
		idxByID[et.ID] = len(tasks)
		tasks = append(tasks, et)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, 0, 0, nil, err
	}

	taskIDs := slices.Sorted(maps.Keys(idxByID))
	if len(taskIDs) > 0 {
		lrows, err := tx.Query(ctx, `
			SELECT task_id, label FROM qm_core.task_labels
			WHERE task_id = ANY($1)
			ORDER BY task_id ASC, label ASC`, taskIDs)
		if err != nil {
			return nil, nil, nil, 0, 0, nil, fmt.Errorf("query export labels: %w", err)
		}
		for lrows.Next() {
			var tid, lbl string
			if err := lrows.Scan(&tid, &lbl); err != nil {
				lrows.Close()
				return nil, nil, nil, 0, 0, nil, err
			}
			tasks[idxByID[tid]].Labels = append(tasks[idxByID[tid]].Labels, lbl)
			labelCount++
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			return nil, nil, nil, 0, 0, nil, err
		}

		drows, err := tx.Query(ctx, `
			SELECT task_id, COALESCE(depends_on_task_id, ''), COALESCE(depends_on_external, ''), dep_type
			FROM qm_core.task_dependencies
			WHERE task_id = ANY($1)
			ORDER BY task_id ASC, id ASC`, taskIDs)
		if err != nil {
			return nil, nil, nil, 0, 0, nil, fmt.Errorf("query export deps: %w", err)
		}
		for drows.Next() {
			var tid, loc, ext, dtype string
			if err := drows.Scan(&tid, &loc, &ext, &dtype); err != nil {
				drows.Close()
				return nil, nil, nil, 0, 0, nil, err
			}
			if ext != "" {
				tasks[idxByID[tid]].Dependencies = append(tasks[idxByID[tid]].Dependencies, store.Dependency{
					DependsOn: ext, Type: dtype, IsExternal: true,
				})
			} else {
				tasks[idxByID[tid]].Dependencies = append(tasks[idxByID[tid]].Dependencies, store.Dependency{
					DependsOn: loc, Type: dtype,
				})
			}
			depCount++
		}
		drows.Close()
		if err := drows.Err(); err != nil {
			return nil, nil, nil, 0, 0, nil, err
		}
		for i := range tasks {
			sortDeps(tasks[i].Dependencies)
		}
	}

	// Notes created at/after cutoff (or all notes if cutoff == nil).
	nrows, err := tx.Query(ctx, `
		SELECT id, task_id, seq, actor, body, created_at
		FROM qm_core.task_notes
		WHERE ($1::timestamptz IS NULL OR created_at >= $1)
		ORDER BY task_id ASC, seq ASC`, cutoff)
	if err != nil {
		return nil, nil, nil, 0, 0, nil, fmt.Errorf("query export notes: %w", err)
	}
	defer nrows.Close()
	for nrows.Next() {
		var n store.TaskNote
		if err := nrows.Scan(&n.ID, &n.TaskID, &n.Seq, &n.Actor, &n.Body, &n.CreatedAt); err != nil {
			return nil, nil, nil, 0, 0, nil, fmt.Errorf("scan export note: %w", err)
		}
		n.CreatedAt = normTime(n.CreatedAt)
		notes = append(notes, n)
	}
	if err := nrows.Err(); err != nil {
		return nil, nil, nil, 0, 0, nil, err
	}

	// Memories created or updated at/after cutoff.
	mrows, err := tx.Query(ctx, `
		SELECT key, value, updated_by, created_at, updated_at
		FROM qm_core.memories
		WHERE ($1::timestamptz IS NULL OR created_at >= $1 OR updated_at >= $1)
		ORDER BY key ASC`, cutoff)
	if err != nil {
		return nil, nil, nil, 0, 0, nil, fmt.Errorf("query export memories: %w", err)
	}
	defer mrows.Close()
	for mrows.Next() {
		var m store.Memory
		if err := mrows.Scan(&m.Key, &m.Value, &m.UpdatedBy, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, nil, nil, 0, 0, nil, fmt.Errorf("scan export memory: %w", err)
		}
		m.CreatedAt = normTime(m.CreatedAt)
		m.UpdatedAt = normTime(m.UpdatedAt)
		memories = append(memories, m)
	}
	if err := mrows.Err(); err != nil {
		return nil, nil, nil, 0, 0, nil, err
	}
	sort.Strings(closedIDs)
	return tasks, notes, memories, labelCount, depCount, closedIDs, nil
}

func encodeJSONL[T any](items []T) ([]byte, error) {
	var buf bytes.Buffer
	for _, it := range items {
		b, err := store.MarshalNoEscape(it)
		if err != nil {
			return nil, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func renderLegacyReplayScript(rep ExportReport, tasks []ExportedTask, notes []store.TaskNote, memories []store.Memory) []byte {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Quartermaster PostgreSQL -> legacy Beads delta export for manual inspection & replay.\n")
	b.WriteString("# Generated: " + rep.ExportedAt.Format(time.RFC3339) + "\n")
	if rep.InstallationID != "" {
		b.WriteString("# Installation: " + rep.InstallationID + " (lineage=" + rep.HistoryLineage + ", schema_epoch=" + strconv.FormatInt(rep.SchemaEpoch, 10) + ")\n")
	}
	if rep.Since != nil {
		b.WriteString("# Cutoff (--since / " + rep.SinceSource + "): " + rep.Since.Format(time.RFC3339) + "\n")
	} else {
		b.WriteString("# Cutoff: all rows\n")
	}
	b.WriteString("# Inspect every command before executing. Closed tasks are commented for explicit review.\n")
	b.WriteString("set -euo pipefail\n\n")

	if len(tasks) > 0 {
		orderedTasks := orderExportTasksParentFirst(tasks)
		b.WriteString("# --- Tasks ---\n")
		for _, t := range orderedTasks {
			b.WriteString("# Task " + t.ID + " (" + t.Status + ", p" + strconv.Itoa(t.Priority) + ")\n")
			common := []string{"--title", t.Title, "-p", strconv.Itoa(t.Priority), "-t", t.Type}
			if t.Status != store.StatusClosed {
				common = append(common, "--status", t.Status)
			}
			if t.Assignee != "" {
				common = append(common, "--assignee", t.Assignee)
			}
			if t.Description != "" {
				common = append(common, "-d", t.Description)
			}
			if t.Design != "" {
				common = append(common, "--design", t.Design)
			}
			if t.AcceptanceCriteria != "" {
				common = append(common, "--acceptance", t.AcceptanceCriteria)
			}
			if t.Parent != "" {
				common = append(common, "--parent", t.Parent)
			}
			if t.DeferUntil != nil && !t.DeferUntil.IsZero() {
				common = append(common, "--defer", t.DeferUntil.UTC().Format(time.RFC3339))
			}
			upd := append([]string{"bd", "update", t.ID}, common...)
			crt := append([]string{"bd", "create", "--id", t.ID}, common...)
			b.WriteString("if " + joinShellCmd([]string{"bd", "show", t.ID}) + " >/dev/null 2>&1; then\n")
			b.WriteString("  " + joinShellCmd(upd) + "\n")
			b.WriteString("else\n")
			b.WriteString("  " + joinShellCmd(crt) + "\n")
			b.WriteString("fi\n")
			for _, lbl := range t.Labels {
				b.WriteString(joinShellCmd([]string{"bd", "label", "add", t.ID, lbl}) + "\n")
			}
			if t.Status == store.StatusClosed {
				closedAtStr := ""
				if t.ClosedAt != nil {
					closedAtStr = t.ClosedAt.Format(time.RFC3339)
				}
				b.WriteString(fmt.Sprintf("# REVIEW BEFORE REPLAY: task %s was closed in PostgreSQL at %s (reason: %q); verify completion before closing in legacy Dolt.\n",
					t.ID, closedAtStr, t.CloseReason))
			}
			b.WriteByte('\n')
		}

		// Emit dependencies in a second pass after every task in the delta exists
		// so forward references (e.g. task A depending on task Z) never fail under
		// set -euo pipefail.
		var depLines []string
		for _, t := range orderedTasks {
			for _, dep := range t.Dependencies {
				if !dep.IsExternal && dep.Type == store.DepParentChild && dep.DependsOn == t.Parent && t.Parent != "" {
					// Pass 1 already passes --parent to bd create/update.
					continue
				}
				args := []string{"bd", "dep", "add", t.ID, dep.DependsOn}
				if dep.Type != "" && dep.Type != store.DepBlocks {
					args = append(args, "--type", dep.Type)
				}
				depLines = append(depLines, joinShellCmd(args))
			}
		}
		if len(depLines) > 0 {
			b.WriteString("# --- Dependencies ---\n")
			for _, line := range depLines {
				b.WriteString(line + "\n")
			}
			b.WriteByte('\n')
		}
	}

	if len(notes) > 0 {
		b.WriteString("# --- Notes ---\n")
		for _, n := range notes {
			args := []string{"bd", "note", n.TaskID, "--", n.Body}
			b.WriteString(joinShellCmd(args) + "\n")
		}
		b.WriteByte('\n')
	}

	if len(memories) > 0 {
		b.WriteString("# --- Memories ---\n")
		for _, m := range memories {
			args := []string{"bd", "remember", "--key", m.Key, "--", m.Value}
			b.WriteString(joinShellCmd(args) + "\n")
		}
		b.WriteByte('\n')
	}

	return []byte(b.String())
}

// orderExportTasksParentFirst returns a deterministic topological ordering of
// exported tasks with every in-delta parent emitted before its children.
func orderExportTasksParentFirst(tasks []ExportedTask) []ExportedTask {
	if len(tasks) <= 1 {
		return tasks
	}
	byID := make(map[string]ExportedTask, len(tasks))
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	ordered := make([]ExportedTask, 0, len(tasks))
	visited := make(map[string]int, len(tasks)) // 0=unvisited, 1=visiting, 2=done
	var visit func(id string)
	visit = func(id string) {
		if visited[id] != 0 {
			return
		}
		visited[id] = 1
		t := byID[id]
		if t.Parent != "" {
			if _, ok := byID[t.Parent]; ok && visited[t.Parent] == 0 {
				visit(t.Parent)
			}
		}
		visited[id] = 2
		ordered = append(ordered, t)
	}
	for _, id := range ids {
		visit(id)
	}
	return ordered
}

func joinShellCmd(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeAtomicPrivateFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".export-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
