package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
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

// ExportLegacy exports full-state task, note, label, dependency, and memory
// reconciliation data from PostgreSQL into opts.OutDir as canonical JSONL files
// plus a human-inspectable, idempotent, shell-quoted bd replay script and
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

	baseline, err := readExportBaseline(ctx, opts)
	if err != nil {
		return ExportReport{}, err
	}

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

	importMeta, err := loadLatestImportRunMetaTx(ctx, tx)
	if err != nil {
		return ExportReport{}, err
	}

	cutoff := resolveExportCutoff(opts, importMeta, &rep)

	snap, err := loadExportSnapshotTx(ctx, tx, cutoff, importMeta, baseline, opts.All)
	if err != nil {
		return ExportReport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ExportReport{}, fmt.Errorf("close export read tx: %w", err)
	}

	snap.Tasks = orderExportTasksParentFirst(snap.Tasks)

	if err := writeExportBundle(outDir, &rep, snap); err != nil {
		return ExportReport{}, err
	}
	return rep, nil
}

func resolveExportCutoff(opts ExportOptions, importMeta exportImportRunMeta, rep *ExportReport) *time.Time {
	// Explicit --since is inclusive (>=); the automatic latest_import_run cutoff
	// advances by 1 microsecond (PostgreSQL TIMESTAMPTZ resolution) so rows
	// imported or normalized at the import timestamp itself are not spuriously
	// re-exported as post-cutover deltas.
	switch {
	case opts.All:
		rep.SinceSource = "all"
		return nil
	case !opts.Since.IsZero():
		t := normTime(opts.Since)
		rep.Since = &t
		rep.SinceSource = "flag"
		return &t
	default:
		if importMeta.HasRun && !importMeta.CompletedAt.IsZero() {
			t := normTime(importMeta.CompletedAt)
			after := t.Add(time.Microsecond)
			rep.Since = &t
			rep.SinceSource = "latest_import_run"
			return &after
		}
		rep.SinceSource = "all"
		return nil
	}
}

func writeExportBundle(outDir string, rep *ExportReport, snap exportSnapshot) error {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fmt.Errorf("create export dir %s: %w", outDir, err)
	}
	if err := os.Chmod(outDir, 0o700); err != nil {
		return fmt.Errorf("chmod export dir %s: %w", outDir, err)
	}

	tasksBytes, err := encodeJSONL(snap.Tasks)
	if err != nil {
		return fmt.Errorf("encode tasks.jsonl: %w", err)
	}
	rawNotes := make([]store.TaskNote, len(snap.Notes))
	for i, ne := range snap.Notes {
		rawNotes[i] = ne.Note
	}
	notesBytes, err := encodeJSONL(rawNotes)
	if err != nil {
		return fmt.Errorf("encode notes.jsonl: %w", err)
	}
	exportedMems := make([]ExportedMemory, 0, len(snap.Memories)+len(snap.MemoryTombstones))
	for _, m := range snap.Memories {
		exportedMems = append(exportedMems, ExportedMemory{
			Key:       m.Key,
			Value:     m.Value,
			UpdatedBy: m.UpdatedBy,
			CreatedAt: m.CreatedAt,
			UpdatedAt: m.UpdatedAt,
		})
	}
	for _, key := range snap.MemoryTombstones {
		exportedMems = append(exportedMems, ExportedMemory{
			Key:     key,
			Deleted: true,
		})
	}
	memBytes, err := encodeJSONL(exportedMems)
	if err != nil {
		return fmt.Errorf("encode memories.jsonl: %w", err)
	}

	replayBytes := renderLegacyReplayScript(*rep, snap)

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
			return fmt.Errorf("write %s: %w", f.name, err)
		}
		rep.Files = append(rep.Files, ExportFileDigest{
			Name:   f.name,
			Bytes:  int64(len(f.data)),
			SHA256: store.SHA256Hex(f.data),
		})
	}

	rep.OK = true
	rep.TaskCount = len(snap.Tasks)
	rep.NoteCount = len(snap.Notes)
	rep.LabelCount = snap.LabelCount
	rep.DepCount = snap.DepCount
	rep.MemoryCount = len(snap.Memories)
	rep.MemoryTombstones = snap.MemoryTombstones
	rep.ClosedTasks = snap.ClosedIDs
	rep.ClosedTaskManifest = snap.ClosedManifest

	manifestBytes, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest.json: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := writeAtomicPrivateFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0o600); err != nil {
		return fmt.Errorf("write manifest.json: %w", err)
	}
	return nil
}

type exportImportRunMeta struct {
	HasRun      bool
	CompletedAt time.Time
	TableCounts map[string]int
}

type exportNoteEntry struct {
	Note           store.TaskNote
	Digest         string
	AllowTextMatch bool
}

type exportSnapshot struct {
	Tasks             []ExportedTask
	Notes             []exportNoteEntry
	Memories          []store.Memory
	MemoryTombstones  []string
	LiveMemoryKeys    []string
	LabelCount        int
	DepCount          int
	ClosedIDs         []string
	ClosedManifest    []ExportedClosedTask
	ReconcileMemories bool
}

func readExportBaseline(ctx context.Context, opts ExportOptions) (*BeadsData, error) {
	if opts.BeadsReader != nil {
		data, err := opts.BeadsReader.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("read export baseline: %w", err)
		}
		return &data, nil
	}
	fromBeads := strings.TrimSpace(opts.FromBeads)
	if fromBeads == "" {
		return nil, nil
	}
	data, err := readLegacyBaselineBD(ctx, filepath.Clean(fromBeads), strings.TrimSpace(opts.BDBin))
	if err != nil {
		return nil, fmt.Errorf("read export baseline from %s: %w", fromBeads, err)
	}
	return &data, nil
}

func readFileHeader(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, maxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}

func resolveLegacyBDBin(explicit string) string {
	if explicit = strings.TrimSpace(explicit); explicit != "" {
		return explicit
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "bd")
		fi, err := os.Stat(cand)
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		if sample, err := readFileHeader(cand, 4096); err == nil {
			if bytes.Contains(sample, []byte("quartermaster shim")) {
				continue
			}
		}
		return cand
	}
	return "bd"
}

func readLegacyBaselineBD(ctx context.Context, beadsDir, bdBin string) (BeadsData, error) {
	bdBin = resolveLegacyBDBin(bdBin)
	runBD := func(args ...string) ([]byte, error) {
		full := append([]string{"--readonly"}, args...)
		cmd := exec.CommandContext(ctx, bdBin, full...)
		env := os.Environ()
		filtered := make([]string, 0, len(env)+2)
		for _, kv := range env {
			if strings.HasPrefix(kv, "BEADS_DIR=") || strings.HasPrefix(kv, "QUARTERMASTER_STORE=") {
				continue
			}
			filtered = append(filtered, kv)
		}
		filtered = append(filtered, "BEADS_DIR="+beadsDir, "QUARTERMASTER_STORE=legacy")
		cmd.Env = filtered
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("bd %s: %w: %s", strings.Join(full, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.Bytes(), nil
	}

	listOut, err := runBD("list", "--all", "--limit", "0", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	tasks, err := decodeBDTaskList(listOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode baseline bd list: %w", err)
	}
	for i := range tasks {
		for j := range tasks[i].Dependencies {
			if strings.HasPrefix(tasks[i].Dependencies[j].DependsOn, "external:") {
				tasks[i].Dependencies[j].IsExternal = true
			}
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })

	memOut, err := runBD("memories", "--json")
	if err != nil {
		return BeadsData{}, err
	}
	memories, err := decodeExportBaselineMemories(memOut)
	if err != nil {
		return BeadsData{}, fmt.Errorf("decode baseline bd memories: %w", err)
	}

	return BeadsData{
		BackendMode: "bd-cli",
		Tasks:       tasks,
		Memories:    memories,
	}, nil
}

func decodeExportBaselineMemories(raw []byte) ([]store.Memory, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []store.Memory
	if err := json.Unmarshal(trimmed, &list); err == nil {
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		list = make([]store.Memory, 0, len(obj))
		for k, v := range obj {
			s, ok := v.(string)
			if !ok {
				continue
			}
			list = append(list, store.Memory{Key: k, Value: s})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		return list, nil
	}
	return nil, fmt.Errorf("%w: unexpected bd memories JSON output", store.ErrCorrupt)
}

func loadLatestImportRunMetaTx(ctx context.Context, tx pgx.Tx) (exportImportRunMeta, error) {
	var completedAt *time.Time
	var countsRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT completed_at, table_counts_json
		FROM qm_core.store_import_runs
		WHERE verified AND completed_at IS NOT NULL
		ORDER BY id DESC LIMIT 1`).Scan(&completedAt, &countsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return exportImportRunMeta{}, nil
	}
	if err != nil {
		return exportImportRunMeta{}, fmt.Errorf("query latest import run: %w", err)
	}
	meta := exportImportRunMeta{HasRun: true}
	if completedAt != nil && !completedAt.IsZero() {
		meta.CompletedAt = normTime(*completedAt)
	}
	if len(countsRaw) > 0 {
		var counts map[string]int
		if err := json.Unmarshal(countsRaw, &counts); err == nil {
			meta.TableCounts = counts
		}
	}
	return meta, nil
}

func loadExportSnapshotTx(
	ctx context.Context,
	tx pgx.Tx,
	cutoff *time.Time,
	importMeta exportImportRunMeta,
	baseline *BeadsData,
	allMode bool,
) (exportSnapshot, error) {
	var snap exportSnapshot

	baseTasks := map[string]store.Task{}
	if baseline != nil {
		for _, bt := range baseline.Tasks {
			baseTasks[bt.ID] = bt
		}
	}

	newTaskIDs, err := loadExportTasksTx(ctx, tx, cutoff, importMeta, baseline, baseTasks, &snap)
	if err != nil {
		return exportSnapshot{}, err
	}

	if len(snap.ClosedIDs) > 0 {
		manifest, err := loadClosedTaskManifestTx(ctx, tx, snap.Tasks, snap.ClosedIDs, baseTasks, baseline != nil, importMeta)
		if err != nil {
			return exportSnapshot{}, err
		}
		snap.ClosedManifest = manifest
	}

	if err := loadExportNotesTx(ctx, tx, cutoff, importMeta, newTaskIDs, allMode, &snap); err != nil {
		return exportSnapshot{}, err
	}

	if err := loadExportMemoriesTx(ctx, tx, cutoff, importMeta, baseline, allMode, &snap); err != nil {
		return exportSnapshot{}, err
	}

	return snap, nil
}

func shouldIncludeClosedForRemovalTx(ctx context.Context, tx pgx.Tx, cutoff *time.Time, importMeta exportImportRunMeta) (bool, error) {
	if cutoff == nil || !importMeta.HasRun || importMeta.CompletedAt.IsZero() {
		return false, nil
	}
	// Always compare surviving pre-import rows against the timestamp at which
	// importMeta.TableCounts was captured (CompletedAt + 1µs), never against a
	// later --since flag, so post-cutover additions before --since cannot mask
	// deleted pre-import rows on closed tasks.
	importCutoff := normTime(importMeta.CompletedAt).Add(time.Microsecond)
	if baseLbls, ok := importMeta.TableCounts["task_labels"]; ok && baseLbls > 0 {
		var surviving int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM qm_core.task_labels WHERE created_at < $1`, importCutoff).Scan(&surviving); err != nil {
			return false, fmt.Errorf("count pre-cutover task_labels: %w", err)
		}
		if surviving < baseLbls {
			return true, nil
		}
	}
	if baseDeps, ok := importMeta.TableCounts["task_dependencies"]; ok && baseDeps > 0 {
		var surviving int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM qm_core.task_dependencies WHERE created_at < $1`, importCutoff).Scan(&surviving); err != nil {
			return false, fmt.Errorf("count pre-cutover task_dependencies: %w", err)
		}
		if surviving < baseDeps {
			return true, nil
		}
	}
	return false, nil
}

func loadExportTasksTx(
	ctx context.Context,
	tx pgx.Tx,
	cutoff *time.Time,
	importMeta exportImportRunMeta,
	baseline *BeadsData,
	baseTasks map[string]store.Task,
	snap *exportSnapshot,
) (map[string]bool, error) {
	includeClosedForRemoval := false
	if baseline == nil {
		var err error
		includeClosedForRemoval, err = shouldIncludeClosedForRemovalTx(ctx, tx, cutoff, importMeta)
		if err != nil {
			return nil, err
		}
	}

	allTasks, matchesCutoff, idxByID, err := queryExportTaskRowsTx(ctx, tx, cutoff, baseline != nil, includeClosedForRemoval)
	if err != nil {
		return nil, err
	}

	if err := attachExportTaskRelationsTx(ctx, tx, allTasks, idxByID); err != nil {
		return nil, err
	}

	newTaskIDs := map[string]bool{}
	for i, et := range allTasks {
		keep := matchesCutoff[i]
		if baseline != nil {
			bt, exists := baseTasks[et.ID]
			if !exists {
				keep = true
				newTaskIDs[et.ID] = true
			} else if !keep && taskDiffersFromBaseline(et, bt) {
				keep = true
			}
		}
		if !keep {
			continue
		}
		snap.Tasks = append(snap.Tasks, et)
		snap.LabelCount += len(et.Labels)
		snap.DepCount += len(et.Dependencies)
		if et.Status == store.StatusClosed {
			snap.ClosedIDs = append(snap.ClosedIDs, et.ID)
		}
	}
	sort.Strings(snap.ClosedIDs)
	return newTaskIDs, nil
}

func queryExportTaskRowsTx(
	ctx context.Context,
	tx pgx.Tx,
	cutoff *time.Time,
	fullScan bool,
	includeClosedForRemoval bool,
) ([]ExportedTask, []bool, map[string]int, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if fullScan {
		rows, err = tx.Query(ctx, `
			SELECT t.id, t.title, t.description, t.design, t.acceptance_criteria, t.status,
				t.priority, t.issue_type, t.assignee, COALESCE(t.parent_id, ''), t.defer_until,
				t.pinned, t.close_reason, t.closed_at, t.incarnation, t.close_admissions,
				t.last_close_eval_state, t.created_at, t.updated_at,
				($1::timestamptz IS NULL
					OR t.created_at >= $1
					OR t.updated_at >= $1
					OR (t.closed_at IS NOT NULL AND t.closed_at >= $1)
					OR EXISTS (SELECT 1 FROM qm_core.task_notes n WHERE n.task_id = t.id AND n.created_at >= $1)
					OR EXISTS (SELECT 1 FROM qm_core.task_labels l WHERE l.task_id = t.id AND l.created_at >= $1)
					OR EXISTS (SELECT 1 FROM qm_core.task_dependencies d WHERE d.task_id = t.id AND d.created_at >= $1)) AS matches_cutoff
			FROM qm_core.tasks t
			ORDER BY t.id ASC`, cutoff)
	} else {
		rows, err = tx.Query(ctx, `
			SELECT t.id, t.title, t.description, t.design, t.acceptance_criteria, t.status,
				t.priority, t.issue_type, t.assignee, COALESCE(t.parent_id, ''), t.defer_until,
				t.pinned, t.close_reason, t.closed_at, t.incarnation, t.close_admissions,
				t.last_close_eval_state, t.created_at, t.updated_at, TRUE
			FROM qm_core.tasks t
			WHERE ($1::timestamptz IS NULL
				OR t.created_at >= $1
				OR t.updated_at >= $1
				OR (t.closed_at IS NOT NULL AND t.closed_at >= $1)
				OR ($2::boolean AND t.status = 'closed')
				OR EXISTS (SELECT 1 FROM qm_core.task_notes n WHERE n.task_id = t.id AND n.created_at >= $1)
				OR EXISTS (SELECT 1 FROM qm_core.task_labels l WHERE l.task_id = t.id AND l.created_at >= $1)
				OR EXISTS (SELECT 1 FROM qm_core.task_dependencies d WHERE d.task_id = t.id AND d.created_at >= $1))
			ORDER BY t.id ASC`, cutoff, includeClosedForRemoval)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("query export tasks: %w", err)
	}
	defer rows.Close()

	var (
		allTasks      []ExportedTask
		matchesCutoff []bool
		idxByID       = map[string]int{}
	)
	for rows.Next() {
		var et ExportedTask
		var deferUntil, closedAt *time.Time
		var matched bool
		if err := rows.Scan(&et.ID, &et.Title, &et.Description, &et.Design, &et.AcceptanceCriteria,
			&et.Status, &et.Priority, &et.Type, &et.Assignee, &et.Parent, &deferUntil,
			&et.Pinned, &et.CloseReason, &closedAt, &et.Incarnation, &et.CloseAdmissions,
			&et.LastCloseEvalState, &et.CreatedAt, &et.UpdatedAt, &matched); err != nil {
			return nil, nil, nil, fmt.Errorf("scan export task: %w", err)
		}
		et.DeferUntil = normTimePtr(deferUntil)
		et.ClosedAt = normTimePtr(closedAt)
		et.CreatedAt = normTime(et.CreatedAt)
		et.UpdatedAt = normTime(et.UpdatedAt)
		et.Labels = []string{}
		et.Dependencies = []store.Dependency{}
		idxByID[et.ID] = len(allTasks)
		allTasks = append(allTasks, et)
		matchesCutoff = append(matchesCutoff, matched)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("iterate export tasks: %w", err)
	}
	return allTasks, matchesCutoff, idxByID, nil
}

func attachExportTaskRelationsTx(ctx context.Context, tx pgx.Tx, allTasks []ExportedTask, idxByID map[string]int) error {
	taskIDs := slices.Sorted(maps.Keys(idxByID))
	if len(taskIDs) == 0 {
		return nil
	}
	lrows, err := tx.Query(ctx, `
		SELECT task_id, label FROM qm_core.task_labels
		WHERE task_id = ANY($1)
		ORDER BY task_id ASC, label ASC`, taskIDs)
	if err != nil {
		return fmt.Errorf("query export labels: %w", err)
	}
	for lrows.Next() {
		var tid, lbl string
		if err := lrows.Scan(&tid, &lbl); err != nil {
			lrows.Close()
			return fmt.Errorf("scan export label: %w", err)
		}
		allTasks[idxByID[tid]].Labels = append(allTasks[idxByID[tid]].Labels, lbl)
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return fmt.Errorf("iterate export labels: %w", err)
	}

	drows, err := tx.Query(ctx, `
		SELECT task_id, COALESCE(depends_on_task_id, ''), COALESCE(depends_on_external, ''), dep_type
		FROM qm_core.task_dependencies
		WHERE task_id = ANY($1)
		ORDER BY task_id ASC, id ASC`, taskIDs)
	if err != nil {
		return fmt.Errorf("query export deps: %w", err)
	}
	for drows.Next() {
		var tid, loc, ext, dtype string
		if err := drows.Scan(&tid, &loc, &ext, &dtype); err != nil {
			drows.Close()
			return fmt.Errorf("scan export dep: %w", err)
		}
		if ext != "" {
			allTasks[idxByID[tid]].Dependencies = append(allTasks[idxByID[tid]].Dependencies, store.Dependency{
				DependsOn: ext, Type: dtype, IsExternal: true,
			})
		} else {
			allTasks[idxByID[tid]].Dependencies = append(allTasks[idxByID[tid]].Dependencies, store.Dependency{
				DependsOn: loc, Type: dtype,
			})
		}
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return fmt.Errorf("iterate export deps: %w", err)
	}
	for i := range allTasks {
		sort.Strings(allTasks[i].Labels)
		sortDeps(allTasks[i].Dependencies)
	}
	return nil
}

func loadExportNotesTx(
	ctx context.Context,
	tx pgx.Tx,
	cutoff *time.Time,
	importMeta exportImportRunMeta,
	newTaskIDs map[string]bool,
	allMode bool,
	snap *exportSnapshot,
) error {
	newTaskIDSlice := slices.Sorted(maps.Keys(newTaskIDs))
	nrows, err := tx.Query(ctx, `
		SELECT id, task_id, seq, actor, body, created_at
		FROM qm_core.task_notes
		WHERE ($1::timestamptz IS NULL OR created_at >= $1 OR task_id = ANY($2))
		ORDER BY task_id ASC, seq ASC`, cutoff, newTaskIDSlice)
	if err != nil {
		return fmt.Errorf("query export notes: %w", err)
	}
	defer nrows.Close()

	var selectedNotes []store.TaskNote
	for nrows.Next() {
		var n store.TaskNote
		if err := nrows.Scan(&n.ID, &n.TaskID, &n.Seq, &n.Actor, &n.Body, &n.CreatedAt); err != nil {
			return fmt.Errorf("scan export note: %w", err)
		}
		n.CreatedAt = normTime(n.CreatedAt)
		selectedNotes = append(selectedNotes, n)
	}
	if err := nrows.Err(); err != nil {
		return fmt.Errorf("iterate export notes: %w", err)
	}

	// Track contiguous seq=1..K prefixes per task so pre-cutover prefix text
	// matching only runs when exported notes start at the beginning of a task's
	// legacy notes field.
	nextExpectedSeq := map[string]int{}
	for _, n := range selectedNotes {
		exp := nextExpectedSeq[n.TaskID]
		if exp == 0 {
			exp = 1
		}
		contiguousFromStart := n.Seq == exp
		if contiguousFromStart {
			nextExpectedSeq[n.TaskID] = exp + 1
		} else {
			nextExpectedSeq[n.TaskID] = -1
		}

		allowTextMatch := false
		if contiguousFromStart && !newTaskIDs[n.TaskID] {
			if allMode || cutoff == nil {
				if !importMeta.HasRun || importMeta.CompletedAt.IsZero() || !n.CreatedAt.After(importMeta.CompletedAt) {
					allowTextMatch = true
				}
			} else if importMeta.HasRun && !importMeta.CompletedAt.IsZero() && !n.CreatedAt.After(importMeta.CompletedAt) {
				allowTextMatch = true
			}
		}
		snap.Notes = append(snap.Notes, exportNoteEntry{
			Note:           n,
			Digest:         noteReplayDigest(n.TaskID, n.Seq, n.Body),
			AllowTextMatch: allowTextMatch,
		})
	}
	return nil
}

func loadExportMemoriesTx(
	ctx context.Context,
	tx pgx.Tx,
	cutoff *time.Time,
	importMeta exportImportRunMeta,
	baseline *BeadsData,
	allMode bool,
	snap *exportSnapshot,
) error {
	mrows, err := tx.Query(ctx, `
		SELECT key, value, updated_by, created_at, updated_at
		FROM qm_core.memories
		ORDER BY key ASC`)
	if err != nil {
		return fmt.Errorf("query export memories: %w", err)
	}
	defer mrows.Close()

	baseMems := map[string]string{}
	if baseline != nil {
		for _, bm := range baseline.Memories {
			baseMems[bm.Key] = bm.Value
		}
	}
	liveKeySet := map[string]bool{}
	for mrows.Next() {
		var m store.Memory
		if err := mrows.Scan(&m.Key, &m.Value, &m.UpdatedBy, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return fmt.Errorf("scan export memory: %w", err)
		}
		m.CreatedAt = normTime(m.CreatedAt)
		m.UpdatedAt = normTime(m.UpdatedAt)
		liveKeySet[m.Key] = true
		snap.LiveMemoryKeys = append(snap.LiveMemoryKeys, m.Key)

		keep := cutoff == nil || !m.CreatedAt.Before(*cutoff) || !m.UpdatedAt.Before(*cutoff)
		if !keep && baseline != nil {
			bv, exists := baseMems[m.Key]
			if !exists || bv != m.Value {
				keep = true
			}
		}
		if keep {
			snap.Memories = append(snap.Memories, m)
		}
	}
	if err := mrows.Err(); err != nil {
		return fmt.Errorf("iterate export memories: %w", err)
	}

	if baseline != nil {
		for _, bm := range baseline.Memories {
			if !liveKeySet[bm.Key] {
				snap.MemoryTombstones = append(snap.MemoryTombstones, bm.Key)
			}
		}
		sort.Strings(snap.MemoryTombstones)
	}

	snap.ReconcileMemories = baseline != nil || importMeta.HasRun || (allMode && len(snap.LiveMemoryKeys) > 0)
	return nil
}

func loadClosedTaskManifestTx(
	ctx context.Context,
	tx pgx.Tx,
	tasks []ExportedTask,
	closedIDs []string,
	baseTasks map[string]store.Task,
	hasBaseline bool,
	importMeta exportImportRunMeta,
) ([]ExportedClosedTask, error) {
	type proofMeta struct {
		closeMode      string
		verifierStatus string
	}
	proofs := map[string]proofMeta{}
	var canReadProofs bool
	if err := tx.QueryRow(ctx, `SELECT has_table_privilege('qm_auth.close_proofs', 'SELECT')`).Scan(&canReadProofs); err != nil {
		return nil, fmt.Errorf("check close_proofs privilege: %w", err)
	}
	if canReadProofs {
		prows, err := tx.Query(ctx, `
			SELECT DISTINCT ON (task_id, task_incarnation)
				task_id, task_incarnation, close_mode, verifier_status
			FROM qm_auth.close_proofs
			WHERE task_id = ANY($1)
			ORDER BY task_id ASC, task_incarnation ASC, id DESC`, closedIDs)
		if err != nil {
			return nil, fmt.Errorf("query close_proofs for export manifest: %w", err)
		}
		for prows.Next() {
			var tid, mode, vstat string
			var inc int
			if err := prows.Scan(&tid, &inc, &mode, &vstat); err != nil {
				prows.Close()
				return nil, fmt.Errorf("scan close_proof: %w", err)
			}
			proofs[tid+"#"+strconv.Itoa(inc)] = proofMeta{closeMode: mode, verifierStatus: vstat}
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return nil, fmt.Errorf("iterate close_proofs: %w", err)
		}
	}

	byID := make(map[string]ExportedTask, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	manifest := make([]ExportedClosedTask, 0, len(closedIDs))
	for _, id := range closedIDs {
		t := byID[id]
		pm := proofs[id+"#"+strconv.Itoa(t.Incarnation)]
		alreadyClosed := false
		if hasBaseline {
			if bt, ok := baseTasks[id]; ok && bt.Status == store.StatusClosed &&
				bt.CloseReason == t.CloseReason &&
				(!importMeta.HasRun || importMeta.CompletedAt.IsZero() || t.ClosedAt == nil || !t.ClosedAt.After(importMeta.CompletedAt)) {
				alreadyClosed = true
			}
		}
		manifest = append(manifest, ExportedClosedTask{
			ID:                      t.ID,
			CloseReason:             t.CloseReason,
			ClosedAt:                t.ClosedAt,
			Incarnation:             t.Incarnation,
			CloseAdmissions:         t.CloseAdmissions,
			LastCloseEvalState:      t.LastCloseEvalState,
			CloseMode:               pm.closeMode,
			VerifierStatus:          pm.verifierStatus,
			AlreadyClosedInBaseline: alreadyClosed,
		})
	}
	return manifest, nil
}

func taskDiffersFromBaseline(pg ExportedTask, base store.Task) bool {
	if pg.Title != base.Title ||
		pg.Description != base.Description ||
		pg.Design != base.Design ||
		pg.AcceptanceCriteria != base.AcceptanceCriteria ||
		pg.Status != base.Status ||
		pg.Priority != base.Priority ||
		pg.Type != base.Type ||
		pg.Assignee != base.Assignee ||
		pg.Parent != base.Parent ||
		pg.Pinned != base.Pinned ||
		pg.CloseReason != base.CloseReason {
		return true
	}
	if !deferTimesEqual(pg.DeferUntil, base.DeferUntil) {
		return true
	}
	baseLabels := slices.Clone(base.Labels)
	sort.Strings(baseLabels)
	baseLabels = slices.Compact(baseLabels)
	if !slices.Equal(pg.Labels, baseLabels) {
		return true
	}
	return !canonicalDepEdgesEqual(pg.Parent, pg.Dependencies, base.Parent, base.Dependencies)
}

func deferTimesEqual(a, b *time.Time) bool {
	az := a == nil || a.IsZero()
	bz := b == nil || b.IsZero()
	if az && bz {
		return true
	}
	if az != bz {
		return false
	}
	return a.UTC().Truncate(time.Second).Equal(b.UTC().Truncate(time.Second))
}

func canonicalDepEdgesEqual(parentA string, depsA []store.Dependency, parentB string, depsB []store.Dependency) bool {
	return slices.Equal(desiredDepPairs(parentA, depsA), desiredDepPairs(parentB, depsB))
}

func depTypePriority(depType string) int {
	switch depType {
	case store.DepParentChild:
		return 0
	case store.DepBlocks, "":
		return 1
	case store.DepRelated:
		return 2
	case store.DepDiscoveredFrom:
		return 3
	default:
		return 4
	}
}

// resolveLegacyReplayDeps selects at most one edge per DependsOn target for
// legacy bd (which enforces unique (issue_id, depends_on_id)) in priority order
// parent-child > blocks > related > discovered-from, returning any dropped
// secondary edge types so replay.sh can record a visible warning comment.
func resolveLegacyReplayDeps(parent string, deps []store.Dependency) (kept []store.Dependency, dropped []store.Dependency) {
	byTarget := map[string]store.Dependency{}
	if parent != "" {
		byTarget[parent] = store.Dependency{DependsOn: parent, Type: store.DepParentChild}
	}
	for _, d := range deps {
		if d.DependsOn == "" {
			continue
		}
		dt := d.Type
		if dt == "" {
			dt = store.DepBlocks
		}
		cand := store.Dependency{DependsOn: d.DependsOn, Type: dt, IsExternal: d.IsExternal}
		prev, exists := byTarget[cand.DependsOn]
		if !exists {
			byTarget[cand.DependsOn] = cand
			continue
		}
		if prev.Type == cand.Type {
			continue
		}
		if depTypePriority(cand.Type) < depTypePriority(prev.Type) {
			dropped = append(dropped, prev)
			byTarget[cand.DependsOn] = cand
		} else {
			dropped = append(dropped, cand)
		}
	}
	kept = make([]store.Dependency, 0, len(byTarget))
	for _, d := range byTarget {
		kept = append(kept, d)
	}
	sortDeps(kept)
	sortDeps(dropped)
	return kept, dropped
}

func desiredDepPairs(parent string, deps []store.Dependency) []string {
	kept, _ := resolveLegacyReplayDeps(parent, deps)
	pairs := make([]string, 0, len(kept))
	for _, d := range kept {
		pairs = append(pairs, d.Type+":"+d.DependsOn)
	}
	sort.Strings(pairs)
	return pairs
}

func noteReplayDigest(taskID string, seq int, body string) string {
	sum := sha256.Sum256([]byte(taskID + "\x00" + strconv.Itoa(seq) + "\x00" + body))
	return hex.EncodeToString(sum[:])[:16]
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

func sanitizeCommentText(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func renderLegacyReplayScript(rep ExportReport, snap exportSnapshot) []byte {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Quartermaster PostgreSQL -> legacy Beads full-state reconciliation replay script.\n")
	b.WriteString("# Generated: " + rep.ExportedAt.Format(time.RFC3339) + "\n")
	if rep.InstallationID != "" {
		b.WriteString("# Installation: " + sanitizeCommentText(rep.InstallationID) + " (lineage=" + sanitizeCommentText(rep.HistoryLineage) + ", schema_epoch=" + strconv.FormatInt(rep.SchemaEpoch, 10) + ")\n")
	}
	if rep.Since != nil {
		b.WriteString("# Cutoff (--since / " + sanitizeCommentText(rep.SinceSource) + "): " + rep.Since.Format(time.RFC3339) + "\n")
	} else {
		b.WriteString("# Cutoff: all rows\n")
	}
	b.WriteString("# Inspect every command before executing. Closed tasks are guarded by QM_REPLAY_APPLY_CLOSES=1\n")
	b.WriteString("# (default fails closed and lists unapplied closures from manifest.json).\n")
	b.WriteString("set -euo pipefail\n")
	b.WriteString("export QUARTERMASTER_STORE=legacy\n\n")

	orderedTasks := orderExportTasksParentFirst(snap.Tasks)
	needTasks := len(orderedTasks) > 0
	needNotes := len(snap.Notes) > 0
	needClosures := len(snap.ClosedManifest) > 0
	needMemoryOps := len(snap.MemoryTombstones) > 0 || snap.ReconcileMemories
	customStatuses := collectCustomStatuses(orderedTasks)

	if needTasks || needNotes || needClosures || needMemoryOps || len(customStatuses) > 0 {
		writeReplayHelpers(&b, needTasks, needNotes, needClosures, needMemoryOps, len(customStatuses) > 0)
	}

	if len(customStatuses) > 0 {
		b.WriteString("# --- Custom Statuses ---\n")
		for _, st := range customStatuses {
			b.WriteString(joinShellCmd([]string{"qm_ensure_custom_status", st}) + "\n")
		}
		b.WriteByte('\n')
	}

	writeReplayTasksSection(&b, orderedTasks)
	writeReplayNotesSection(&b, snap.Notes)
	writeReplayMemoriesSection(&b, snap)
	writeReplayClosuresSection(&b, snap.ClosedManifest)

	return []byte(b.String())
}

func writeReplayTasksSection(b *strings.Builder, orderedTasks []ExportedTask) {
	if len(orderedTasks) == 0 {
		return
	}
	b.WriteString("# --- Tasks ---\n")
	for _, t := range orderedTasks {
		b.WriteString("# Task " + t.ID + " (" + t.Status + ", p" + strconv.Itoa(t.Priority) + ")\n")
		deferVal := ""
		if t.DeferUntil != nil && !t.DeferUntil.IsZero() {
			deferVal = t.DeferUntil.UTC().Format(time.RFC3339)
		}

		// Use --flag=value form for user-controlled strings so leading-dash
		// values (e.g. "-urgent", "--help", "-d") are never parsed as flags.
		upd := []string{
			"bd", "update", t.ID, "--force",
			"--title=" + t.Title, "-p", strconv.Itoa(t.Priority), "-t", t.Type,
		}
		if t.Status != store.StatusClosed {
			upd = append(upd, "--status", t.Status)
		}
		upd = append(upd,
			"--assignee="+t.Assignee,
			"--description="+t.Description,
			"--design="+t.Design,
			"--acceptance="+t.AcceptanceCriteria,
			"--parent="+t.Parent,
			"--defer="+deferVal,
		)
		if len(t.Labels) == 0 {
			upd = append(upd, "--set-labels=")
		} else {
			for _, lbl := range t.Labels {
				upd = append(upd, "--set-labels="+lbl)
			}
		}

		createStatus := t.Status
		if createStatus == store.StatusClosed {
			createStatus = store.StatusOpen
		}
		crt := []string{
			"bd", "create", "--id", t.ID, "--force", "--no-inherit-labels",
			"--title=" + t.Title, "-p", strconv.Itoa(t.Priority), "-t", t.Type,
			"--status", createStatus,
			"--assignee=" + t.Assignee,
			"--description=" + t.Description,
			"--design=" + t.Design,
			"--acceptance=" + t.AcceptanceCriteria,
		}
		if deferVal != "" {
			crt = append(crt, "--defer="+deferVal)
		}
		if t.Parent != "" {
			crt = append(crt, "--deps="+store.DepParentChild+":"+t.Parent)
		}

		depRemoveArgs := append([]string{"qm_reconcile_deps_remove", t.ID}, desiredDepPairs(t.Parent, t.Dependencies)...)

		b.WriteString("if " + joinShellCmd([]string{"qm_task_exists", t.ID}) + "; then\n")
		b.WriteString("  " + joinShellCmd(depRemoveArgs) + "\n")
		b.WriteString("  " + joinShellCmd(upd) + "\n")
		b.WriteString("else\n")
		b.WriteString("  " + joinShellCmd(crt) + "\n")
		for _, lbl := range t.Labels {
			b.WriteString("  " + joinShellCmd([]string{"bd", "label", "add", "--", t.ID, lbl}) + "\n")
		}
		b.WriteString("fi\n")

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

	// Emit non-parent-child dependencies in a second pass after every task
	// in the export exists so forward references never fail under set -e.
	var depLines []string
	for _, t := range orderedTasks {
		kept, dropped := resolveLegacyReplayDeps(t.Parent, t.Dependencies)
		for _, d := range dropped {
			depLines = append(depLines, fmt.Sprintf("# WARNING: legacy bd allows one edge per pair; dropped lower-priority dependency %s -> %s (%s) in replay.sh (preserved in tasks.jsonl).",
				sanitizeCommentText(t.ID), sanitizeCommentText(d.DependsOn), sanitizeCommentText(d.Type)))
		}
		for _, dep := range kept {
			if !dep.IsExternal && dep.Type == store.DepParentChild && dep.DependsOn == t.Parent && t.Parent != "" {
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

func writeReplayNotesSection(b *strings.Builder, notes []exportNoteEntry) {
	if len(notes) == 0 {
		return
	}
	b.WriteString("# --- Notes ---\n")
	for _, ne := range notes {
		allowFlag := "0"
		if ne.AllowTextMatch {
			allowFlag = "1"
		}
		checkArgs := []string{"qm_has_note", ne.Note.TaskID, ne.Digest, allowFlag, ne.Note.Body}
		markArgs := []string{"qm_mark_note", ne.Note.TaskID, ne.Digest}
		b.WriteString("if ! " + joinShellCmd(checkArgs) + "; then\n")
		if strings.TrimSpace(ne.Note.Body) == "" {
			b.WriteString("  " + joinShellCmd([]string{"qm_append_blank_note", ne.Note.TaskID, ne.Note.Body}) + "\n")
		} else {
			b.WriteString("  if ! " + joinShellCmd([]string{"qm_flush_leading_blanks_with_note", ne.Note.TaskID, ne.Note.Body}) + "; then\n")
			b.WriteString("    " + joinShellCmd([]string{"bd", "note", ne.Note.TaskID, "--", ne.Note.Body}) + "\n")
			b.WriteString("  fi\n")
		}
		b.WriteString("  " + joinShellCmd(markArgs) + "\n")
		b.WriteString("fi\n")
	}
	b.WriteString("qm_flush_leading_blanks_tail\n\n")
}

func writeReplayMemoriesSection(b *strings.Builder, snap exportSnapshot) {
	if len(snap.Memories) == 0 && len(snap.MemoryTombstones) == 0 && !snap.ReconcileMemories {
		return
	}
	b.WriteString("# --- Memories ---\n")
	for _, m := range snap.Memories {
		args := []string{"bd", "remember", "--key", m.Key, "--", m.Value}
		b.WriteString(joinShellCmd(args) + "\n")
	}
	for _, key := range snap.MemoryTombstones {
		b.WriteString(joinShellCmd([]string{"qm_forget_memory", key}) + "\n")
	}
	if snap.ReconcileMemories {
		args := append([]string{"qm_reconcile_memories"}, snap.LiveMemoryKeys...)
		b.WriteString(joinShellCmd(args) + "\n")
	}
	b.WriteByte('\n')
}

func writeReplayClosuresSection(b *strings.Builder, closedManifest []ExportedClosedTask) {
	if len(closedManifest) == 0 {
		return
	}
	b.WriteString("# --- Guarded Closures ---\n")
	for _, cm := range closedManifest {
		closedAtStr := ""
		if cm.ClosedAt != nil {
			closedAtStr = cm.ClosedAt.Format(time.RFC3339)
		}
		b.WriteString(joinShellCmd([]string{
			"qm_reconcile_close",
			cm.ID,
			cm.CloseReason,
			closedAtStr,
			strconv.Itoa(cm.CloseAdmissions),
		}) + "\n")
	}
	b.WriteString(`if [[ "${#QM_UNREPLAYED_CLOSES[@]}" -gt 0 ]]; then
  echo "FAIL-CLOSED: ${#QM_UNREPLAYED_CLOSES[@]} task(s) are closed in PostgreSQL but require guarded closure in legacy Beads:" >&2
  for item in "${QM_UNREPLAYED_CLOSES[@]}"; do
    echo "  - $item" >&2
  done
  echo "Inspect closed_task_manifest in manifest.json, then either close each task manually or re-run with QM_REPLAY_APPLY_CLOSES=1." >&2
  exit 2
fi
`)
}

func collectCustomStatuses(tasks []ExportedTask) []string {
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.Status == store.StatusNeedsMe || t.Status == store.StatusPaused {
			seen[t.Status] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func writeReplayHelpers(b *strings.Builder, needTasks, needNotes, needClosures, needMemoryOps, needCustomStatus bool) {
	b.WriteString("# --- Reconciliation Helpers ---\n")
	if needTasks || needNotes || needClosures || needMemoryOps {
		b.WriteString(`qm_require_json_tool() {
  if command -v jq >/dev/null 2>&1 || command -v python3 >/dev/null 2>&1; then
    return 0
  fi
  echo "FAIL-CLOSED: replay.sh requires jq or python3 on PATH to inspect bd --json state." >&2
  exit 1
}

`)
	}
	if needTasks || needNotes || needClosures {
		b.WriteString(`QM_LAST_SHOW_JSON=""
QM_LAST_SHOW_HAS_JSON=0

qm_task_exists() {
  local out
  QM_LAST_SHOW_JSON=""
  QM_LAST_SHOW_HAS_JSON=0
  if ! out="$(bd show "$1" --json 2>/dev/null)"; then
    return 1
  fi
  case "$out" in
    \[*)
      QM_LAST_SHOW_JSON="$out"
      QM_LAST_SHOW_HAS_JSON=1
      ;;
  esac
  return 0
}

qm_show_json() {
  local out
  if ! out="$(bd show "$1" --json 2>/dev/null)"; then
    return 1
  fi
  case "$out" in
    \[*) printf '%s' "$out" ;;
    *) return 1 ;;
  esac
}

`)
	}
	if needCustomStatus {
		b.WriteString(`qm_ensure_custom_status() {
  local want="$1" cur norm
  cur="$(bd config get status.custom 2>/dev/null || true)"
  case "$cur" in
    *"(not set)"*|"")
      bd config set status.custom "$want" >/dev/null
      ;;
    *)
      norm="${cur// /}"
      if [[ ",${norm}," != *",${want},"* ]]; then
        bd config set status.custom "${cur},${want}" >/dev/null
      fi
      ;;
  esac
}

`)
	}
	if needTasks {
		b.WriteString(`qm_json_task_dep_state() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -r 'if type == "array" and length > 0 then "\((.[0].dependency_count // 0))\t\((.[0].unresolvable_dependencies // 0))\t\(((.[0].dependencies // []) | length))" else "0\t0\t0" end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
if isinstance(data, list) and data:
    row = data[0]
    dc = row.get("dependency_count") or 0
    uc = row.get("unresolvable_dependencies") or 0
    sc = len(row.get("dependencies") or [])
    print(f"{dc}\t{uc}\t{sc}")
else:
    print("0\t0\t0")'
  fi
}

qm_json_task_deps() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -r 'if type == "array" and length > 0 then (.[0].dependencies // []) else [] end | .[] | "\(.type // .dependency_type // "")\t\(.depends_on_id // .id // "")"'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
deps = (data[0].get("dependencies") or []) if isinstance(data, list) and data else []
for d in deps:
    t = d.get("type") or d.get("dependency_type") or ""
    dst = d.get("depends_on_id") or d.get("id") or ""
    if dst:
        print(f"{t}\t{dst}")'
  fi
}

qm_reconcile_deps_remove() {
  local id="$1"; shift
  local raw dep_state dep_lines dep_cnt unres_cnt shown_cnt cur_type cur_target desired found
  if [[ "$QM_LAST_SHOW_HAS_JSON" -eq 0 ]]; then
    return 0
  fi
  qm_require_json_tool
  dep_state="$(qm_json_task_dep_state "$QM_LAST_SHOW_JSON")"
  IFS=$'\t' read -r dep_cnt unres_cnt shown_cnt <<< "$dep_state"
  if [[ "$dep_cnt" -eq 0 && "$unres_cnt" -eq 0 && "$shown_cnt" -eq 0 ]]; then
    return 0
  fi
  if [[ "$unres_cnt" -gt 0 || "$shown_cnt" -lt "$dep_cnt" ]]; then
    raw="$(bd list --id "$id" --all --json)"
  else
    raw="$QM_LAST_SHOW_JSON"
  fi
  dep_lines="$(qm_json_task_deps "$raw")"
  while IFS=$'\t' read -r cur_type cur_target; do
    [[ -z "$cur_target" ]] && continue
    found=0
    if [[ $# -gt 0 ]]; then
      for desired in "$@"; do
        if [[ "$desired" == "${cur_type}:${cur_target}" ]]; then
          found=1
          break
        fi
      done
    fi
    if [[ "$found" -eq 0 ]]; then
      bd dep remove "$id" "$cur_target"
    fi
  done <<< "$dep_lines"
}

`)
	}
	if needNotes {
		b.WriteString(`QM_NOTE_CACHE_ID=""
QM_NOTE_CACHE_HAS_JSON=0
QM_NOTE_CACHE_META=""
QM_NOTE_CACHE_INIT_NOTES=""
QM_NOTE_PREFIX_POS=0
QM_NOTE_PREFIX_ACTIVE=0
QM_NOTE_LEADING_BLANKS_ID=""
QM_NOTE_LEADING_BLANKS=0

qm_json_task_replay_notes() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -r 'if type == "array" and length > 0 then (.[0].metadata.qm_replay_notes // "") else "" end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
meta = (data[0].get("metadata") or {}) if isinstance(data, list) and data else {}
print(meta.get("qm_replay_notes") or "")'
  fi
}

qm_json_task_notes_sentinel() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -j 'if type == "array" and length > 0 then ((.[0].notes // "") + "X") else "X" end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
notes = (data[0].get("notes") or "") if isinstance(data, list) and data else ""
sys.stdout.write(notes + "X")'
  fi
}

qm_json_note_prefix_match() {
  if command -v jq >/dev/null 2>&1; then
    jq -rn --arg notes "$1" --argjson pos "$2" --arg body "$3" '
      if $notes == "" then halt_error(1)
      else
        ($notes | split("\n")) as $nl |
        (if $body == "" then [""] else ($body | split("\n")) end) as $bl |
        ($bl | length) as $blen |
        if ($pos + $blen <= ($nl | length)) and ($nl[$pos:$pos+$blen] == $bl) then
          ($pos + $blen)
        else
          halt_error(1)
        end
      end'
  else
    python3 -c 'import sys
notes = sys.argv[1]
pos = int(sys.argv[2])
body = sys.argv[3]
if notes == "":
    sys.exit(1)
nl = notes.split("\n")
bl = body.split("\n")
blen = len(bl)
if pos + blen <= len(nl) and nl[pos:pos+blen] == bl:
    print(pos + blen)
    sys.exit(0)
sys.exit(1)' "$1" "$2" "$3"
  fi
}

qm_flush_leading_blanks_tail() {
  local id="$QM_NOTE_LEADING_BLANKS_ID" n="$QM_NOTE_LEADING_BLANKS" pad="" i
  if [[ "$n" -le 0 || -z "$id" ]]; then
    QM_NOTE_LEADING_BLANKS_ID=""
    QM_NOTE_LEADING_BLANKS=0
    return 0
  fi
  QM_NOTE_LEADING_BLANKS_ID=""
  QM_NOTE_LEADING_BLANKS=0
  if [[ "$n" -ge 2 ]]; then
    for ((i = 1; i < n; i++)); do
      pad+=$'\n'
    done
    bd update "$id" --force "--notes=${pad}" >/dev/null
  fi
}

qm_flush_leading_blanks_with_note() {
  local id="$1" body="$2" n="$QM_NOTE_LEADING_BLANKS" pad="" i
  if [[ "$QM_NOTE_LEADING_BLANKS_ID" != "$id" || "$n" -le 0 ]]; then
    return 1
  fi
  QM_NOTE_LEADING_BLANKS_ID=""
  QM_NOTE_LEADING_BLANKS=0
  for ((i = 0; i < n; i++)); do
    pad+=$'\n'
  done
  bd update "$id" --force "--notes=${pad}${body}" >/dev/null
  return 0
}

qm_append_blank_note() {
  local id="$1" body="$2" json raw cur pad="" i
  if [[ "$QM_NOTE_CACHE_HAS_JSON" -eq 0 ]]; then
    return 0
  fi
  if ! json="$(qm_show_json "$id")"; then
    return 0
  fi
  qm_require_json_tool
  raw="$(qm_json_task_notes_sentinel "$json")"
  cur="${raw%X}"
  if [[ -n "$cur" ]]; then
    bd update "$id" --force "--notes=${cur}"$'\n'"${body}" >/dev/null
    return 0
  fi
  if [[ -n "$body" ]]; then
    if [[ "$QM_NOTE_LEADING_BLANKS_ID" == "$id" && "$QM_NOTE_LEADING_BLANKS" -gt 0 ]]; then
      for ((i = 0; i < QM_NOTE_LEADING_BLANKS; i++)); do
        pad+=$'\n'
      done
      QM_NOTE_LEADING_BLANKS_ID=""
      QM_NOTE_LEADING_BLANKS=0
    fi
    bd update "$id" --force "--notes=${pad}${body}" >/dev/null
    return 0
  fi
  if [[ "$QM_NOTE_LEADING_BLANKS_ID" != "$id" ]]; then
    qm_flush_leading_blanks_tail
    QM_NOTE_LEADING_BLANKS_ID="$id"
    QM_NOTE_LEADING_BLANKS=0
  fi
  QM_NOTE_LEADING_BLANKS=$((QM_NOTE_LEADING_BLANKS + 1))
}

qm_load_note_cache() {
  local id="$1" json raw
  if [[ "$QM_NOTE_CACHE_ID" == "$id" ]]; then
    return 0
  fi
  qm_flush_leading_blanks_tail
  QM_NOTE_CACHE_ID="$id"
  QM_NOTE_PREFIX_POS=0
  QM_NOTE_PREFIX_ACTIVE=0
  if json="$(qm_show_json "$id")"; then
    qm_require_json_tool
    QM_NOTE_CACHE_HAS_JSON=1
    QM_NOTE_CACHE_META="$(qm_json_task_replay_notes "$json")"
    raw="$(qm_json_task_notes_sentinel "$json")"
    QM_NOTE_CACHE_INIT_NOTES="${raw%X}"
    if [[ -n "$QM_NOTE_CACHE_INIT_NOTES" ]]; then
      QM_NOTE_PREFIX_ACTIVE=1
    fi
  else
    QM_NOTE_CACHE_HAS_JSON=0
    QM_NOTE_CACHE_META=""
    QM_NOTE_CACHE_INIT_NOTES=""
  fi
}

qm_mark_note() {
  local id="$1" digest="$2" next
  qm_load_note_cache "$id"
  if [[ "$QM_NOTE_CACHE_HAS_JSON" -eq 0 ]]; then
    return 0
  fi
  if [[ ",${QM_NOTE_CACHE_META}," == *",${digest},"* ]]; then
    return 0
  fi
  if [[ -z "$QM_NOTE_CACHE_META" ]]; then
    next="$digest"
  else
    next="${QM_NOTE_CACHE_META},${digest}"
  fi
  bd update "$id" --force --set-metadata "qm_replay_notes=${next}" >/dev/null
  QM_NOTE_CACHE_META="$next"
}

qm_has_note() {
  local id="$1" digest="$2" allow_text="$3" body="$4" next_pos
  qm_load_note_cache "$id"
  if [[ "$QM_NOTE_CACHE_HAS_JSON" -eq 0 ]]; then
    return 1
  fi
  if [[ ",${QM_NOTE_CACHE_META}," == *",${digest},"* ]]; then
    if [[ "$QM_NOTE_PREFIX_ACTIVE" -eq 1 ]]; then
      if next_pos="$(qm_json_note_prefix_match "$QM_NOTE_CACHE_INIT_NOTES" "$QM_NOTE_PREFIX_POS" "$body" 2>/dev/null)"; then
        QM_NOTE_PREFIX_POS="$next_pos"
      else
        QM_NOTE_PREFIX_ACTIVE=0
      fi
    fi
    return 0
  fi
  if [[ "$allow_text" == "1" && "$QM_NOTE_PREFIX_ACTIVE" -eq 1 ]]; then
    if next_pos="$(qm_json_note_prefix_match "$QM_NOTE_CACHE_INIT_NOTES" "$QM_NOTE_PREFIX_POS" "$body" 2>/dev/null)"; then
      QM_NOTE_PREFIX_POS="$next_pos"
      qm_mark_note "$id" "$digest"
      return 0
    fi
    QM_NOTE_PREFIX_ACTIVE=0
  fi
  return 1
}

`)
	}
	if needMemoryOps {
		b.WriteString(`qm_json_memory_keys() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -r 'if type == "object" then to_entries[] | select(.value | type == "string") | .key elif type == "array" then .[] | select(type == "object" and (.key | type == "string")) | .key else empty end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "{}")
if isinstance(data, dict):
    for k, v in data.items():
        if isinstance(v, str):
            print(k)
elif isinstance(data, list):
    for item in data:
        if isinstance(item, dict) and isinstance(item.get("key"), str):
            print(item["key"])'
  fi
}

qm_forget_memory() {
  local target="$1" raw mem_keys k
  qm_require_json_tool
  raw="$(bd memories --json)"
  mem_keys="$(qm_json_memory_keys "$raw")"
  while IFS= read -r k; do
    if [[ "$k" == "$target" ]]; then
      bd forget -- "$target"
      return 0
    fi
  done <<< "$mem_keys"
}

qm_reconcile_memories() {
  local raw mem_keys k live found
  qm_require_json_tool
  raw="$(bd memories --json)"
  mem_keys="$(qm_json_memory_keys "$raw")"
  while IFS= read -r k; do
    [[ -z "$k" ]] && continue
    found=0
    if [[ $# -gt 0 ]]; then
      for live in "$@"; do
        if [[ "$live" == "$k" ]]; then
          found=1
          break
        fi
      done
    fi
    if [[ "$found" -eq 0 ]]; then
      bd forget -- "$k"
    fi
  done <<< "$mem_keys"
}

`)
	}
	if needClosures {
		b.WriteString(`QM_UNREPLAYED_CLOSES=()

qm_json_task_status() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -r 'if type == "array" and length > 0 then (.[0].status // "") else "" end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
print((data[0].get("status") or "") if isinstance(data, list) and data else "")'
  fi
}

qm_json_task_close_reason_sentinel() {
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$1" | jq -j 'if type == "array" and length > 0 then ((.[0].close_reason // "") + "X") else "X" end'
  else
    printf '%s' "$1" | python3 -c 'import json,sys
data = json.loads(sys.stdin.read() or "[]") or []
reason = (data[0].get("close_reason") or "") if isinstance(data, list) and data else ""
sys.stdout.write(reason + "X")'
  fi
}

qm_reconcile_close() {
  local id="$1" reason="$2" closed_at="$3" admissions="$4"
  local json cur_status raw_reason cur_reason reason_matches=0
  cur_status=""
  cur_reason=""
  if json="$(qm_show_json "$id")"; then
    qm_require_json_tool
    cur_status="$(qm_json_task_status "$json")"
    raw_reason="$(qm_json_task_close_reason_sentinel "$json")"
    cur_reason="${raw_reason%X}"
    if [[ "$cur_status" == "closed" ]]; then
      if [[ "$cur_reason" == "$reason" ]] || [[ -z "$reason" && "$cur_reason" == "Closed" ]]; then
        reason_matches=1
      fi
      if [[ "$reason_matches" -eq 1 ]]; then
        return 0
      fi
    fi
  fi
  if [[ "${QM_REPLAY_APPLY_CLOSES:-0}" == "1" ]]; then
    if [[ "$admissions" -le 0 ]]; then
      echo "ERROR: refusing to close $id without close admission proof (close_admissions=$admissions)" >&2
      QM_UNREPLAYED_CLOSES+=("$id (missing close_admissions; closed_at=$closed_at)")
      return 0
    fi
    if [[ "$cur_status" == "closed" ]]; then
      # Reopen first so bd close updates close_reason instead of retaining the stale reason.
      bd update "$id" --force --status open >/dev/null
    fi
    if [[ -n "$reason" ]]; then
      bd --quiet close "$id" --force "--reason=${reason}"
    else
      bd --quiet close "$id" --force
    fi
  else
    QM_UNREPLAYED_CLOSES+=("$id (legacy_status=${cur_status:-unknown}, legacy_reason=${cur_reason}, closed_at=$closed_at, close_admissions=$admissions, reason=$reason)")
  fi
}

`)
	}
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
