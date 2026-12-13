package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// ============================================================================
// quartermaster store import [--dry-run|--verify-only]
// ============================================================================

func storeImportCmd(e storeOpsEnv, args []string) error {
	explicitNow := e.Now
	e = e.withDefaults()
	fs := flag.NewFlagSet("store import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)

	fromBeads := fs.String("from-beads", "", "legacy .beads directory path (default: $BEADS_DIR or configured repo .beads)")
	fromState := fs.String("from-state", "", "legacy Quartermaster state directory path (default: $QUARTERMASTER_STATE_DIR or XDG state dir)")
	fromSnapshot := fs.Bool("from-snapshot", false, "source is an offline snapshot (skip live-writer quiescence checks)")
	dryRun := fs.Bool("dry-run", false, "stage full import and 3-tier parity check in a rolled-back transaction (zero writes to live DB)")
	verifyOnly := fs.Bool("verify-only", false, "read-only 3-tier parity certification against an already-imported PostgreSQL store")
	installIDFlag := fs.String("installation-id", "", "override installation_id for qm_core.store_identity")
	lineageFlag := fs.String("history-lineage", "", "override history_lineage for qm_core.store_identity")
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store import: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store import takes no positional arguments, got %q", pos)
	}
	if *dryRun && *verifyOnly {
		return errors.New("store import: --dry-run and --verify-only are mutually exclusive")
	}

	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}

	beadsPath := resolveImportBeadsDir(e, *fromBeads)
	statePath := resolveImportStateDir(e, *fromState)

	installID := strings.TrimSpace(*installIDFlag)
	if installID == "" {
		installID = expectedID
	} else if expectedID != "" && installID != expectedID {
		return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("%w: --installation-id %q conflicts with cluster metadata installation_id %q", store.ErrConflict, installID, expectedID))
	}

	db, err := openImportPostgresDB(e.Ctx, paths, installID, strings.TrimSpace(*userFlag), *verifyOnly)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	defer db.Close()

	// For a live (non-dry-run, non-verify-only) import, idempotently converge
	// roles and SQL migrations before staging data. Dry-run stages schema inside
	// its rolled-back transaction so live DB receives zero writes.
	if !*dryRun && !*verifyOnly {
		if _, err := db.Migrate(e.Ctx); err != nil {
			return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("apply PostgreSQL migrations before import: %w", err))
		}
	}

	var reader importer.BeadsReader
	if beadsPath != "" {
		reader = buildLegacyBeadsReader(e.Ctx, beadsPath, strings.TrimSpace(*fromBeads) == "")
	}

	opts := importer.Options{
		FromBeads:      beadsPath,
		FromState:      statePath,
		FromSnapshot:   *fromSnapshot,
		DryRun:         *dryRun,
		VerifyOnly:     *verifyOnly,
		InstallationID: installID,
		HistoryLineage: strings.TrimSpace(*lineageFlag),
		ExpectedPGData: paths.PGData,
		BeadsReader:    reader,
		Now:            explicitNow,
	}

	rep, err := importer.Import(e.Ctx, db, opts)
	if *asJSON {
		_ = emitStoreJSON(e.Stdout, rep)
		if err != nil {
			return &exitError{code: 1}
		}
		return nil
	}
	writeStoreImportHuman(e.Stdout, rep)
	return err
}

func emitStoreImportError(w io.Writer, asJSON bool, err error) error {
	if asJSON {
		_ = emitStoreJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return &exitError{code: 1}
	}
	return err
}

func writeStoreImportHuman(w io.Writer, rep importer.ImportReport) {
	status := "FAILED"
	if rep.OK && rep.Verified {
		status = "VERIFIED"
	}
	fmt.Fprintf(w, "store import (%s): %s\n", rep.Mode, status)
	fmt.Fprintf(w, "  source:           %s\n", rep.SourceBackend)
	fmt.Fprintf(w, "  committed:        %v\n", rep.Committed)
	fmt.Fprintf(w, "  installation_id:  %s (schema_epoch=%d)\n", rep.InstallationID, rep.SchemaEpoch)
	if rep.EventLogEpoch != "" {
		fmt.Fprintf(w, "  event_log_epoch:  %s\n", rep.EventLogEpoch)
	}
	fmt.Fprintf(w, "  tasks:            %d (open=%d, active=%d, closed=%d, ready=%d parity=%v)\n",
		rep.TableCounts["tasks"], rep.TableCounts["tasks_open"], rep.TableCounts["tasks_active"],
		rep.TableCounts["tasks_closed"], rep.ReadyTaskCount, rep.ReadyTasksParity)
	fmt.Fprintf(w, "  notes/labels/dep: %d / %d / %d\n",
		rep.TableCounts["task_notes"], rep.TableCounts["task_labels"], rep.TableCounts["task_dependencies"])
	fmt.Fprintf(w, "  memories/events:  %d / %d\n", rep.TableCounts["memories"], rep.TableCounts["events"])
	if rep.StateRootSource != "" {
		fmt.Fprintf(w, "  state_root:       %s (parity=%v, commits=%d valid=%v)\n",
			rep.StateRootSource, rep.StateRootParity, rep.CommitChainCount, rep.CommitChainValid)
	}
	if len(rep.NormalizedLegacyClosed) > 0 {
		fmt.Fprintf(w, "  legacy_closed:    %d normalized with import_legacy_closed proof\n", len(rep.NormalizedLegacyClosed))
	}
	if len(rep.DedupedReviewRounds) > 0 {
		fmt.Fprintf(w, "  deduped_rounds:   %d pre-reset duplicate review rounds collapsed\n", len(rep.DedupedReviewRounds))
	}
	if len(rep.DanglingReferences) > 0 {
		fmt.Fprintf(w, "  dangling_refs:    %d historical references reported\n", len(rep.DanglingReferences))
	}
	fmt.Fprintf(w, "  key_hygiene (D9): ok=%v (excluded=%v)\n", rep.KeyHygiene.OK, rep.KeyHygiene.ExcludedKeyFiles)
	for _, f := range rep.ParityFailures {
		fmt.Fprintf(w, "  FAILURE: %s\n", f)
	}
}

// ============================================================================
// quartermaster store export-legacy --out <dir>
// ============================================================================

func storeExportLegacyCmd(e storeOpsEnv, args []string) error {
	explicitNow := e.Now
	e = e.withDefaults()
	fs := flag.NewFlagSet("store export-legacy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)

	outDir := fs.String("out", "", "output directory for JSONL deltas, replay.sh, and manifest.json")
	sinceStr := fs.String("since", "", "export deltas at or after RFC3339 timestamp (default: latest verified import run)")
	allFlag := fs.Bool("all", false, "export all tasks, notes, labels, dependencies, and memories")
	fromBeads := fs.String("from-beads", "", "optional legacy .beads baseline directory for exact removals and memory tombstones")
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store export-legacy: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store export-legacy takes no positional arguments, got %q", pos)
	}
	if strings.TrimSpace(*outDir) == "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store export-legacy: --out DIR is required"))
	}
	if *allFlag && strings.TrimSpace(*sinceStr) != "" {
		return emitStoreImportError(e.Stdout, *asJSON, errors.New("store export-legacy: --all and --since are mutually exclusive"))
	}

	var since time.Time
	if raw := strings.TrimSpace(*sinceStr); raw != "" {
		parsed, perr := parseBeadsTimeFlag(raw)
		if perr != nil {
			return emitStoreImportError(e.Stdout, *asJSON, fmt.Errorf("store export-legacy: --since: %w", perr))
		}
		since = parsed
	}

	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	db, err := openImportPostgresDB(e.Ctx, paths, expectedID, strings.TrimSpace(*userFlag), false)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	defer db.Close()

	expOpts := importer.ExportOptions{
		OutDir: strings.TrimSpace(*outDir),
		Since:  since,
		All:    *allFlag,
		Now:    explicitNow,
	}
	if raw := strings.TrimSpace(*fromBeads); raw != "" {
		beadsPath := filepath.Clean(raw)
		if cfg, ok := resolveDoltServerConfig(beadsPath, false); ok {
			probeCtx, cancel := context.WithTimeout(e.Ctx, 2*time.Second)
			conn, derr := dialMySQL(probeCtx, cfg)
			cancel()
			if derr == nil {
				_ = conn.Close()
				expOpts.BeadsReader = &doltServerBeadsReader{beadsDir: beadsPath, cfg: cfg}
			} else {
				expOpts.FromBeads = beadsPath
			}
		} else {
			expOpts.FromBeads = beadsPath
		}
	}

	rep, err := importer.ExportLegacy(e.Ctx, db, expOpts)
	if err != nil {
		return emitStoreImportError(e.Stdout, *asJSON, err)
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, rep)
	}
	fmt.Fprintf(e.Stdout, "exported legacy rollback delta to %s\n", rep.OutDir)
	if rep.Since != nil {
		fmt.Fprintf(e.Stdout, "  cutoff:   %s (%s)\n", rep.Since.Format(time.RFC3339), rep.SinceSource)
	} else {
		fmt.Fprintf(e.Stdout, "  cutoff:   %s\n", rep.SinceSource)
	}
	fmt.Fprintf(wOrStdout(e.Stdout), "  tasks:    %d (closed requiring review: %d)\n", rep.TaskCount, len(rep.ClosedTasks))
	fmt.Fprintf(wOrStdout(e.Stdout), "  notes:    %d\n", rep.NoteCount)
	fmt.Fprintf(wOrStdout(e.Stdout), "  labels:   %d\n", rep.LabelCount)
	fmt.Fprintf(wOrStdout(e.Stdout), "  deps:     %d\n", rep.DepCount)
	if len(rep.MemoryTombstones) > 0 {
		fmt.Fprintf(wOrStdout(e.Stdout), "  memories: %d (tombstones: %d)\n", rep.MemoryCount, len(rep.MemoryTombstones))
	} else {
		fmt.Fprintf(wOrStdout(e.Stdout), "  memories: %d\n", rep.MemoryCount)
	}
	fmt.Fprintf(wOrStdout(e.Stdout), "  files:    tasks.jsonl, notes.jsonl, memories.jsonl, replay.sh, manifest.json\n")
	return nil
}

func wOrStdout(w io.Writer) io.Writer {
	if w != nil {
		return w
	}
	return os.Stdout
}

// ============================================================================
// Helpers: store path resolution, fail-closed Postgres Open, Dolt SQL reader
// ============================================================================

func resolveImportStorePaths(e storeOpsEnv, pf storePathFlags) (storePaths, string, error) {
	pgMajor := storeMinPGMajor
	if pf.pgData != "" {
		if b, err := os.ReadFile(filepath.Join(pf.pgData, "PG_VERSION")); err == nil {
			if m, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && m >= storeMinPGMajor {
				pgMajor = m
			}
		}
	}
	if bins, err := resolveStoreBinaries(e.Ctx, e.Platform, ""); err == nil && bins.Major >= storeMinPGMajor {
		pgMajor = bins.Major
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, pgMajor)
	if err != nil {
		return storePaths{}, "", err
	}
	expectedID := ""
	if meta, hasMeta, merr := loadStoreClusterMeta(paths.ClusterMetaPath()); merr != nil {
		return storePaths{}, "", merr
	} else if hasMeta {
		expectedID = strings.TrimSpace(meta.InstallationID)
	}
	return paths, expectedID, nil
}

func openImportPostgresDB(ctx context.Context, paths storePaths, expectedID, role string, requireIdentity bool) (*postgres.DB, error) {
	return postgres.Open(ctx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   role,
		ExpectedInstallationID: expectedID,
		ExpectedPGData:         paths.PGData,
		RequireIdentityTable:   requireIdentity,
		AllowEmptyIdentity:     false,
	})
}

func resolveImportBeadsDir(e storeOpsEnv, flagVal string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return filepath.Clean(v)
	}
	if e.Platform.getenv != nil {
		if v := strings.TrimSpace(e.Platform.getenv("BEADS_DIR")); v != "" {
			return filepath.Clean(v)
		}
	}
	if cfg, err := loadConfig(); err == nil && strings.TrimSpace(cfg.Repo) != "" {
		cand := filepath.Join(cfg.Repo, ".beads")
		if fi, serr := os.Stat(cand); serr == nil && fi.IsDir() {
			return cand
		}
	}
	return ""
}

func resolveImportStateDir(e storeOpsEnv, flagVal string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return filepath.Clean(v)
	}
	if e.Platform.getenv != nil {
		if v := strings.TrimSpace(e.Platform.getenv("QUARTERMASTER_STATE_DIR")); v != "" {
			return filepath.Clean(v)
		}
	}
	return stateDir()
}

// buildLegacyBeadsReader prefers a direct read-only Dolt SQL reader when
// beadsDir is configured for server mode and reachable, falling back cleanly to
// `bd --readonly` for embedded Dolt or offline snapshots.
func buildLegacyBeadsReader(ctx context.Context, beadsDir string, allowAmbientEnv bool) importer.BeadsReader {
	if cfg, ok := resolveDoltServerConfig(beadsDir, allowAmbientEnv); ok {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := dialMySQL(probeCtx, cfg)
		cancel()
		if err == nil {
			_ = conn.Close()
			return &doltServerBeadsReader{beadsDir: beadsDir, cfg: cfg}
		}
	}
	return importer.NewLegacyBDBeadsReader(beadsDir, "", !allowAmbientEnv)
}

// doltServerBeadsReader reads tasks, ready_issues, memories (kv.memory.*),
// optional wait_authority_state/wait_authority_commits, and dolt_hashof('HEAD')
// directly from a server-mode Dolt SQL database in read-only mode.
type doltServerBeadsReader struct {
	beadsDir string
	cfg      mysqlConnConfig
}

func (r *doltServerBeadsReader) Fingerprint(ctx context.Context) (importer.BeadsFingerprint, error) {
	conn, err := dialMySQL(ctx, r.cfg)
	if err != nil {
		return importer.BeadsFingerprint{}, fmt.Errorf("dial dolt server for fingerprint: %w", err)
	}
	defer func() { _ = conn.Close() }()
	rows, err := conn.query("SELECT dolt_hashof('HEAD')")
	if err != nil {
		return importer.BeadsFingerprint{}, fmt.Errorf("query dolt HEAD commit: %w", err)
	}
	head := ""
	if len(rows) > 0 && len(rows[0]) > 0 && rows[0][0].valid {
		head = strings.TrimSpace(rows[0][0].val)
	}
	if head == "" {
		return importer.BeadsFingerprint{}, fmt.Errorf("%w: dolt_hashof('HEAD') returned empty commit hash", store.ErrUnavailable)
	}
	wrows, err := conn.query("SHOW VARIABLES WHERE Variable_name = CONCAT(database(), '_working')")
	if err != nil {
		return importer.BeadsFingerprint{}, fmt.Errorf("query dolt working-set hash: %w", err)
	}
	working := ""
	if len(wrows) > 0 && len(wrows[0]) >= 2 && wrows[0][1].valid {
		working = strings.TrimSpace(wrows[0][1].val)
	}
	if working == "" {
		return importer.BeadsFingerprint{}, fmt.Errorf("%w: dolt working-set hash variable returned empty", store.ErrUnavailable)
	}
	return importer.CaptureBeadsDirFingerprint(r.beadsDir, head, working)
}

func (r *doltServerBeadsReader) Read(ctx context.Context) (importer.BeadsData, error) {
	conn, err := dialMySQL(ctx, r.cfg)
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("dial dolt server: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// Discover optional extended issue columns so older schemas never error.
	cols := map[string]bool{}
	colRows, err := conn.query("SHOW COLUMNS FROM issues")
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt issues columns: %w", err)
	}
	for _, cr := range colRows {
		if len(cr) > 0 && cr[0].valid {
			cols[strings.ToLower(strings.TrimSpace(cr[0].val))] = true
		}
	}
	optCol := func(name, fallback string) string {
		if cols[name] {
			return name
		}
		return fallback
	}

	issueSQL := fmt.Sprintf(
		"SELECT id, title, notes, description, %s, %s, created_at, status, priority, issue_type, assignee, updated_at, closed_at, close_reason, %s, %s, %s, %s FROM issues ORDER BY id ASC",
		optCol("design", "''"),
		optCol("acceptance_criteria", "''"),
		optCol("defer_until", "NULL"),
		optCol("pinned", "0"),
		optCol("ephemeral", "0"),
		optCol("is_template", "0"),
	)
	rows, err := conn.query(issueSQL)
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt issues: %w", err)
	}

	tasks := make([]store.Task, 0, len(rows))
	idxByID := make(map[string]int, len(rows))
	for _, row := range rows {
		if len(row) < 18 {
			continue
		}
		prio, _ := strconv.Atoi(row[8].val)
		var deferUntil *time.Time
		if dt := parseMySQLTime(row[14]); !dt.IsZero() {
			deferUntil = &dt
		}
		t := store.Task{
			ID:                 row[0].val,
			Title:              row[1].val,
			Notes:              row[2].val,
			Description:        row[3].val,
			Design:             row[4].val,
			AcceptanceCriteria: row[5].val,
			CreatedAt:          parseMySQLTime(row[6]),
			Status:             row[7].val,
			Priority:           prio,
			Type:               row[9].val,
			Assignee:           row[10].val,
			UpdatedAt:          parseMySQLTime(row[11]),
			ClosedAt:           parseMySQLTime(row[12]),
			CloseReason:        row[13].val,
			DeferUntil:         deferUntil,
			Pinned:             parseMySQLBool(row[15]),
			Ephemeral:          parseMySQLBool(row[16]),
			IsTemplate:         parseMySQLBool(row[17]),
		}
		idxByID[t.ID] = len(tasks)
		tasks = append(tasks, t)
	}

	lblRows, err := conn.query("SELECT issue_id, label FROM labels ORDER BY issue_id, label")
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt labels: %w", err)
	}
	for _, lr := range lblRows {
		if len(lr) >= 2 && lr[1].valid {
			if idx, ok := idxByID[lr[0].val]; ok {
				tasks[idx].Labels = append(tasks[idx].Labels, lr[1].val)
			}
		}
	}

	depRows, err := conn.query("SELECT issue_id, type, COALESCE(depends_on_issue_id, ''), COALESCE(depends_on_wisp_id, ''), COALESCE(depends_on_external, '') FROM dependencies ORDER BY issue_id, id")
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt dependencies: %w", err)
	}
	for _, dr := range depRows {
		if len(dr) < 5 {
			continue
		}
		idx, ok := idxByID[dr[0].val]
		if !ok {
			continue
		}
		depType := dr[1].val
		depID := dr[2].val
		isExt := false
		if depID == "" {
			depID = dr[3].val
		}
		if depID == "" && dr[4].val != "" {
			depID = dr[4].val
			isExt = true
		}
		if depID == "" {
			continue
		}
		tasks[idx].Dependencies = append(tasks[idx].Dependencies, store.Dependency{
			DependsOn:  depID,
			Type:       depType,
			IsExternal: isExt,
		})
		if depType == store.DepParentChild && tasks[idx].Parent == "" && !isExt {
			tasks[idx].Parent = depID
		}
	}

	var readyIDs []string
	readyRows, err := conn.query("SELECT id FROM ready_issues WHERE status = 'open' AND (is_template = 0 OR is_template IS NULL) AND (pinned = 0 OR pinned IS NULL) ORDER BY priority ASC, created_at ASC, id ASC")
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt ready_issues: %w", err)
	}
	for _, rr := range readyRows {
		if len(rr) > 0 && rr[0].valid && rr[0].val != "" {
			readyIDs = append(readyIDs, rr[0].val)
		}
	}

	var memories []store.Memory
	memRows, err := conn.query("SELECT `key`, value FROM config WHERE `key` LIKE 'kv.memory.%' ORDER BY `key` ASC")
	if err != nil {
		return importer.BeadsData{}, fmt.Errorf("query dolt memories: %w", err)
	}
	for _, mr := range memRows {
		if len(mr) < 2 || !mr[0].valid {
			continue
		}
		k := strings.TrimPrefix(mr[0].val, "kv.memory.")
		if k != "" {
			memories = append(memories, store.Memory{Key: k, Value: mr[1].val})
		}
	}

	auth, err := readDoltAuthorityTables(conn)
	if err != nil {
		return importer.BeadsData{}, err
	}

	return importer.BeadsData{
		BackendMode: "dolt-server",
		Tasks:       tasks,
		ReadyIDs:    readyIDs,
		Memories:    memories,
		Authority:   auth,
	}, nil
}

func readDoltAuthorityTables(conn *mysqlConn) (*importer.AuthorityData, error) {
	tables, err := conn.query("SHOW TABLES LIKE 'wait_authority_state'")
	if err != nil {
		return nil, fmt.Errorf("query dolt wait_authority_state presence: %w", err)
	}
	if len(tables) == 0 {
		return nil, nil
	}
	stateRows, err := conn.query("SELECT installation_id, state_json FROM wait_authority_state ORDER BY installation_id ASC")
	if err != nil {
		return nil, fmt.Errorf("query wait_authority_state: %w", err)
	}
	if len(stateRows) == 0 {
		return nil, nil
	}
	if len(stateRows) > 1 {
		ids := make([]string, len(stateRows))
		for i, r := range stateRows {
			ids[i] = r[0].val
		}
		return nil, fmt.Errorf("%w: wait_authority_state contains multiple installations (%s)", store.ErrCorrupt, strings.Join(ids, ", "))
	}
	var snap waitauthority.StateSnapshot
	if err := json.Unmarshal([]byte(stateRows[0][1].val), &snap); err != nil {
		return nil, fmt.Errorf("%w: decode wait_authority_state.state_json: %v", store.ErrCorrupt, err)
	}
	auth := &importer.AuthorityData{Snapshot: &snap}

	ctables, err := conn.query("SHOW TABLES LIKE 'wait_authority_commits'")
	if err != nil {
		return nil, fmt.Errorf("query dolt wait_authority_commits presence: %w", err)
	}
	if len(ctables) > 0 {
		crows, err := conn.query("SELECT installation_id, commit_pos, fence_term, state_root, committed_at FROM wait_authority_commits WHERE installation_id = " + sqlQuote(snap.Meta.InstallationID) + " ORDER BY commit_pos ASC")
		if err != nil {
			return nil, fmt.Errorf("query wait_authority_commits: %w", err)
		}
		for _, cr := range crows {
			if len(cr) < 5 {
				continue
			}
			pos, _ := strconv.ParseUint(cr[1].val, 10, 64)
			term, _ := strconv.ParseUint(cr[2].val, 10, 64)
			auth.Commits = append(auth.Commits, importer.LegacyAuthorityCommit{
				InstallationID: cr[0].val,
				CommitPos:      pos,
				FenceTerm:      term,
				StateRoot:      cr[3].val,
				CommittedAt:    parseMySQLTime(cr[4]),
			})
		}
	}
	slices.SortFunc(auth.Commits, func(a, b importer.LegacyAuthorityCommit) int {
		switch {
		case a.CommitPos < b.CommitPos:
			return -1
		case a.CommitPos > b.CommitPos:
			return 1
		default:
			return 0
		}
	})
	return auth, nil
}

func parseMySQLBool(f mysqlField) bool {
	if !f.valid {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(f.val)) {
	case "1", "true", "t", "yes":
		return true
	default:
		return false
	}
}
