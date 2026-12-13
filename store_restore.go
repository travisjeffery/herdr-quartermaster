package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// ============================================================================
// quartermaster store restore (live logical PGDATA staging & verification)
// ============================================================================

const storeRestoreUsage = `usage:
  quartermaster store restore [options] --file PATH [--into DIR] [--json]

Restore a verified logical ` + "`store backup`" + ` custom-format archive into a fresh,
previously absent PGDATA directory without starting PostgreSQL or touching
outside-PGDATA keys, configuration, reopen journal, or authority witness.

Safety invariants:
  - Requires an explicit --file PATH (never guesses an archive).
  - Verifies archive SHA-256 and backup-time row-parity manifest (.parity.json)
    before touching disk, and refuses cross-installation archives.
  - Refuses an existing destination (--into or default --pgdata), any live
    PostgreSQL postmaster on the target socket, or any destination overlapping
    config, state keys, backups, WAL archive, or authority witness directories.
  - Stages initdb (--data-checksums), role bootstrap, pg_restore
    (--exit-on-error --single-transaction), FK/CHECK validation, qm_auth hash
    chain check, qm_views read-only check, full qm_core/qm_auth row-parity
    check, and clean fast shutdown in a private sibling directory before
    atomically renaming into the destination.
  - Does not start PostgreSQL or reopen writers. Start the restored cluster in
    maintenance-only isolation and complete ` + "`store reopen`" + ` / ` + "`store witness`" + `
    before restarting services (see docs/store-live-restore.md).

Options are the common store options of quartermaster store help, plus:
  --file PATH   logical .dump archive to restore (required)
  --into DIR    absent PGDATA directory to create (default: --pgdata)
  --json        emit JSON output
`

func init() {
	storeSubcommands["restore"] = storeRestoreCmd
}

type storeRestoreOptions struct {
	File string
	Into string
}

type storeRestoreResult struct {
	OK                     bool                                 `json:"ok"`
	Archive                string                               `json:"archive"`
	SHA256                 string                               `json:"sha256"`
	ParityManifestFile     string                               `json:"parity_manifest_file,omitempty"`
	ParityTablesChecked    int                                  `json:"parity_tables_checked"`
	ParityRowsChecked      int64                                `json:"parity_rows_checked"`
	ParityTablesSHA256     string                               `json:"parity_tables_sha256,omitempty"`
	ParityMismatches       []postgres.BackupParityTableMismatch `json:"parity_mismatches,omitempty"`
	InstallationID         string                               `json:"installation_id,omitempty"`
	HistoryLineage         string                               `json:"history_lineage,omitempty"`
	RestoredSchemaVersion  *int                                 `json:"restored_schema_version,omitempty"`
	ValidatedConstraints   int                                  `json:"validated_constraints"`
	AuthCommitsChecked     int                                  `json:"auth_commits_checked"`
	ViewsChecked           int                                  `json:"views_checked"`
	Into                   string                               `json:"into"`
	Database               string                               `json:"database"`
	SnapshotCapturedAt     time.Time                            `json:"snapshot_captured_at,omitempty"`
	RPOStatement           string                               `json:"rpo_statement,omitempty"`
	PreservedOutsidePGDATA []string                             `json:"preserved_outside_pgdata,omitempty"`
	Checks                 []storeCheckResult                   `json:"checks"`
	NextSteps              []string                             `json:"next_steps,omitempty"`
	RestoredAt             time.Time                            `json:"restored_at"`
}

func storeRestoreCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store restore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)
	var o storeRestoreOptions
	fs.StringVar(&o.File, "file", "", "logical .dump archive to restore (required)")
	fs.StringVar(&o.Into, "into", "", "absent PGDATA directory to create (default: --pgdata)")
	asJSON := fs.Bool("json", false, "emit JSON output")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeRestoreUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store restore: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store restore takes no positional arguments, got %q", pos)
	}

	res, err := storeRestore(e, pf, o)
	if *asJSON {
		if err != nil && len(res.Checks) == 0 {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
		} else {
			_ = emitStoreJSON(e.Stdout, res)
		}
		if err != nil || !res.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	for _, c := range res.Checks {
		mark := "PASS"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Fprintf(e.Stdout, "[%s] %s: %s\n", mark, c.Name, c.Detail)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Stdout, "restore staged into %s (installation=%s, parity=%d tables/%d rows, constraints=%d, commits=%d, views=%d)\n",
		res.Into, res.InstallationID, res.ParityTablesChecked, res.ParityRowsChecked,
		res.ValidatedConstraints, res.AuthCommitsChecked, res.ViewsChecked)
	if res.RPOStatement != "" {
		fmt.Fprintf(e.Stdout, "rpo: %s\n", res.RPOStatement)
	}
	for _, s := range res.NextSteps {
		fmt.Fprintln(e.Stdout, "next: "+s)
	}
	return nil
}

func resolveStoreStateDirOn(p platformEnv) (string, error) {
	p = p.withDefaults()
	for _, k := range envNames("STATE_DIR") {
		if d := strings.TrimSpace(p.getenv(k)); d != "" {
			return absStorePath(d)
		}
	}
	home, err := p.homeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("resolve home directory for state dir: %w", err)
	}
	base := strings.TrimSpace(p.getenv("XDG_STATE_HOME"))
	if !filepath.IsAbs(base) {
		base = filepath.Join(home, ".local", "state")
	}
	return absStorePath(filepath.Join(base, toolName))
}

func storeRestore(e storeOpsEnv, pf storePathFlags, o storeRestoreOptions) (storeRestoreResult, error) {
	e = e.withDefaults()
	now := e.Now().UTC()
	res := storeRestoreResult{RestoredAt: now}
	add := func(name string, ok bool, detail string) {
		res.Checks = append(res.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	fail := func(name string, err error) (storeRestoreResult, error) {
		if name != "" {
			add(name, false, err.Error())
		}
		res.OK = false
		return res, err
	}

	rawFile := strings.TrimSpace(o.File)
	if rawFile == "" {
		return fail("select_archive", errors.New("store restore requires explicit --file PATH"))
	}
	archivePath, err := absStorePath(rawFile)
	if err != nil {
		return fail("select_archive", err)
	}
	res.Archive = archivePath

	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return fail("binaries", err)
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return fail("paths", err)
	}
	res.Database = paths.Database

	digest, err := verifyArchiveSHA256(archivePath)
	if err != nil {
		return fail("sha256", err)
	}
	res.SHA256 = digest
	add("sha256", true, fmt.Sprintf("verified %s", digest))

	parityPath, manifest, perr := readAndVerifyBackupParityManifest(archivePath, digest, paths.Database)
	res.ParityManifestFile = parityPath
	if perr != nil {
		return fail("parity_manifest", perr)
	}
	res.ParityTablesSHA256 = manifest.TablesSHA256
	res.SnapshotCapturedAt = manifest.CapturedAt.UTC()
	add("parity_manifest", true, fmt.Sprintf("loaded %s (%d table(s), %d row(s), captured %s)",
		filepath.Base(parityPath), manifest.TableCount, manifest.TotalRows, res.SnapshotCapturedAt.Format(time.RFC3339)))

	meta, hasMeta, merr := loadStoreClusterMeta(paths.ClusterMetaPath())
	if merr != nil {
		return fail("cluster_meta", fmt.Errorf("cluster metadata check failed: %w", merr))
	}
	manifestInstID := manifest.EffectiveInstallationID()
	expectedID := ""
	if hasMeta {
		expectedID = strings.TrimSpace(meta.InstallationID)
		if expectedID == "" {
			return fail("cluster_meta", fmt.Errorf("cluster metadata %s has empty installation_id", paths.ClusterMetaPath()))
		}
		if manifestInstID != "" && manifestInstID != expectedID {
			return fail("cluster_meta", fmt.Errorf("archive installation_id %q does not match cluster.json %q (refusing cross-installation restore)",
				manifestInstID, expectedID))
		}
		add("cluster_meta", true, fmt.Sprintf("matches cluster.json installation_id=%s", expectedID))
	} else if manifestInstID != "" {
		expectedID = manifestInstID
		add("cluster_meta", true, fmt.Sprintf("cluster.json absent; using manifest installation_id=%s", expectedID))
	} else {
		return fail("cluster_meta", errors.New("neither cluster.json nor parity manifest carries an installation_id (refusing unmarked restore)"))
	}

	into := strings.TrimSpace(o.Into)
	if into == "" {
		into = paths.PGData
	}
	into, err = absStorePath(into)
	if err != nil {
		return fail("destination", err)
	}
	res.Into = into
	intoIsStore := storeSameCanonicalPath(into, paths.PGData)

	if err := requireAbsentRestoreDest(into); err != nil {
		return fail("destination", err)
	}

	// Refuse restoring into the configured PGDATA while a postmaster is still live on the store socket.
	uid := e.Platform.getuid()
	if intoIsStore {
		if checkStorePrivateDir(paths.SocketDir, uid) == nil {
			if _, readyErr := runPGCmd(e.Ctx, nil, bins.PGIsReady,
				"-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database); readyErr == nil {
				return fail("quiescence", fmt.Errorf("PostgreSQL is still accepting connections on %s:%d; quiesce services and stop PostgreSQL before restoring into %s",
					paths.SocketDir, paths.Port, into))
			}
		}
		add("quiescence", true, "target PGDATA is absent and no live postmaster is active on the target socket")
	} else {
		add("quiescence", true, "destination directory is absent (staging outside configured PGDATA; target socket not checked)")
	}

	// Refuse any destination overlapping outside-PGDATA custody directories.
	stateRoot, serr := resolveStoreStateDirOn(e.Platform)
	if serr != nil {
		return fail("outside_pgdata", serr)
	}
	witnessDir, werr := resolveAuthorityWitnessDir("", e.Cfg.Store, e.Platform.getenv)
	if werr != nil && !errors.Is(werr, errAuthorityWitnessNotConfigured) {
		return fail("outside_pgdata", fmt.Errorf("invalid authority witness configuration: %w", werr))
	}
	protected := []struct {
		label string
		path  string
	}{
		{"config_dir", paths.ConfigDir},
		{"backup_dir", paths.BackupDir},
		{"archive_parent", filepath.Dir(archivePath)},
		{"state_dir", stateRoot},
	}
	if paths.ArchiveDir != "" {
		protected = append(protected, struct {
			label string
			path  string
		}{"wal_archive_dir", paths.ArchiveDir})
	}
	if witnessDir != "" {
		protected = append(protected, struct {
			label string
			path  string
		}{"authority_witness_dir", witnessDir})
	}
	for _, p := range protected {
		if p.path == "" {
			continue
		}
		if storePathWithin(into, p.path) || storePathWithin(p.path, into) {
			return fail("outside_pgdata", fmt.Errorf("restore destination %s overlaps protected outside-PGDATA %s (%s)", into, p.label, p.path))
		}
	}
	preserved := collectPreservedOutsidePGDATA(paths, stateRoot, witnessDir)
	res.PreservedOutsidePGDATA = preserved
	add("outside_pgdata", true, fmt.Sprintf("destination isolated from keys/config/witness (%d outside-PGDATA path(s) preserved untouched)", len(preserved)))

	// Stage into a private sibling directory on the target parent filesystem
	// so the final os.Rename into `into` is atomic.
	parentDir := filepath.Dir(into)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return fail("stage_dir", fmt.Errorf("prepare destination parent %s: %w", parentDir, err))
	}
	suffix, err := storeRandSuffix()
	if err != nil {
		return fail("stage_dir", err)
	}
	stageDir := filepath.Join(parentDir, fmt.Sprintf(".%s-restore-%s", filepath.Base(into), suffix))
	if err := ensureStorePrivateDir(stageDir, uid); err != nil {
		return fail("stage_dir", fmt.Errorf("prepare staging PGDATA %s: %w", stageDir, err))
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if out, ierr := runPGCmd(e.Ctx, nil, bins.InitDB,
		"--data-checksums",
		"--encoding=UTF8",
		"--locale=C.UTF-8",
		"--auth-local=peer",
		"--auth-host=reject",
		"--no-instructions",
		"-D", stageDir,
	); ierr != nil {
		return fail("initdb", fmt.Errorf("initdb staging PGDATA failed: %v: %s", ierr, strings.TrimSpace(string(out))))
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return fail("initdb", err)
	}
	add("initdb", true, "initialized fresh PGDATA with data_checksums=on, UTF8, C.UTF-8, peer/reject auth")

	// Start a private maintenance-only postmaster (no TCP, archiving disabled).
	tmpDir, err := mkShortTempDir("qmr", storeDefaultPort)
	if err != nil {
		return fail("maintenance_start", fmt.Errorf("create private socket dir: %w", err))
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpSock := filepath.Join(tmpDir, "s")
	if err := os.MkdirAll(tmpSock, 0o700); err != nil {
		return fail("maintenance_start", err)
	}
	tmpLog := filepath.Join(tmpDir, "restore.log")
	pgOpts := fmt.Sprintf("-c listen_addresses='' -c unix_socket_directories=%s -c unix_socket_permissions=0700 -c port=%d -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c archive_mode=off -c shared_buffers=32MB -c max_connections=16",
		pgConfQuote(tmpSock), storeDefaultPort)
	if out, serr := runPGCmd(e.Ctx, nil, bins.PGCtl, "-D", stageDir, "-l", tmpLog, "-w", "-t", "30", "-o", pgOpts, "start"); serr != nil {
		logTail, _ := os.ReadFile(tmpLog)
		return fail("maintenance_start", fmt.Errorf("start private restore postmaster: %v: %s\n%s", serr, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail))))
	}
	pgStopped := false
	defer func() {
		if !pgStopped {
			stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", stageDir, "-m", "fast", "-w", "-t", "30", "stop")
		}
	}()

	bootstrapSQL := buildThrowawayBootstrapSQL(paths.Database)
	if _, stderr, berr := runPGCmdSplit(e.Ctx, nil, bootstrapSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(storeDefaultPort), "-d", "postgres",
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); berr != nil {
		return fail("bootstrap", fmt.Errorf("bootstrap roles/database: %v: %s", berr, strings.TrimSpace(stderr)))
	}
	hardenPublicSQL := "REVOKE CREATE ON SCHEMA public FROM PUBLIC;\nREVOKE ALL ON SCHEMA public FROM qm_readonly;\n"
	if _, stderr, herr := runPGCmdSplit(e.Ctx, nil, hardenPublicSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(storeDefaultPort), "-d", paths.Database,
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); herr != nil {
		return fail("bootstrap", fmt.Errorf("harden schema public: %v: %s", herr, strings.TrimSpace(stderr)))
	}

	if out, rerr := runPGCmd(e.Ctx, nil, bins.PGRestore,
		"--exit-on-error",
		"--single-transaction",
		"-h", tmpSock,
		"-p", strconv.Itoa(storeDefaultPort),
		"-d", paths.Database,
		archivePath,
	); rerr != nil {
		return fail("pg_restore", fmt.Errorf("pg_restore failed: %v: %s", rerr, strings.TrimSpace(string(out))))
	}
	add("pg_restore", true, "pg_restore --exit-on-error --single-transaction succeeded")

	// Verify restored schema head, constraints, auth hash chain, views, and row-level parity.
	restoredHasM, restoredVer, smerr := querySchemaMigrationHead(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if smerr != nil {
		return fail("schema_migrations", smerr)
	}
	if restoredHasM {
		vCopy := restoredVer
		res.RestoredSchemaVersion = &vCopy
		add("schema_migrations", true, fmt.Sprintf("restored schema_migrations head=%d", restoredVer))
	} else {
		add("schema_migrations", true, "no qm_core.schema_migrations table in archive (pre-migration cluster)")
	}

	validatedCount, cerr := verifyRestoredConstraints(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if cerr != nil {
		return fail("constraints", cerr)
	}
	res.ValidatedConstraints = validatedCount
	add("constraints", true, fmt.Sprintf("%d FK/CHECK constraint(s) valid, 0 violations", validatedCount))

	commitsChecked, aerr := verifyRestoredAuthHashChain(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if aerr != nil {
		return fail("auth_hash_chain", aerr)
	}
	res.AuthCommitsChecked = commitsChecked
	if commitsChecked >= 0 {
		add("auth_hash_chain", true, fmt.Sprintf("%d commit(s) verified gap-free with intact state_root chain", commitsChecked))
	} else {
		res.AuthCommitsChecked = 0
		add("auth_hash_chain", true, "no qm_auth.commits table in archive (pre-migration cluster)")
	}

	viewsChecked, verr := verifyRestoredViewsReadonly(e.Ctx, bins.PSQL, tmpSock, storeDefaultPort, paths.Database)
	if verr != nil {
		return fail("qm_views_readonly", verr)
	}
	res.ViewsChecked = viewsChecked
	if viewsChecked >= 0 {
		add("qm_views_readonly", true, fmt.Sprintf("%d view(s) executed cleanly under qm_readonly", viewsChecked))
	} else {
		res.ViewsChecked = 0
		add("qm_views_readonly", true, "no qm_views schema in archive (pre-migration cluster)")
	}

	restoredParity, parityDiff, rperr := verifyRestoredRowParity(e.Ctx, tmpSock, storeDefaultPort, paths.Database, manifest)
	if rperr != nil {
		return fail("row_parity", rperr)
	}
	res.ParityTablesChecked = restoredParity.TableCount
	res.ParityRowsChecked = restoredParity.TotalRows
	if !parityDiff.OK {
		res.ParityMismatches = parityDiff.TableMismatches
		return fail("row_parity", fmt.Errorf("row-level parity mismatch against %s: %s", filepath.Base(parityPath), parityDiff.ErrorSummary()))
	}
	add("row_parity", true, fmt.Sprintf("%d table(s), %d row(s) matched backup-time manifest (sha256=%s)",
		restoredParity.TableCount, restoredParity.TotalRows, restoredParity.TablesSHA256))

	installID := strings.TrimSpace(restoredParity.InstallationID)
	if installID != "" && expectedID != "" && installID != expectedID {
		return fail("installation_identity", fmt.Errorf("restored qm_core.store_identity installation_id %q != expected %q", installID, expectedID))
	}
	if installID == "" {
		installID = expectedID
	}
	res.InstallationID = installID
	res.HistoryLineage = restoredParity.HistoryLineage

	// Stamp Quartermaster database ownership marker and re-assert public schema lockdown.
	markerSQL := fmt.Sprintf("COMMENT ON DATABASE %s IS %s;\nREVOKE CREATE ON SCHEMA public FROM PUBLIC;\nREVOKE ALL ON SCHEMA public FROM qm_readonly;\n",
		pgSQLIdent(paths.Database), pgSQLString(storeIdentityCommentPrefix+installID))
	if _, stderr, merr := runPGCmdSplit(e.Ctx, nil, markerSQL, bins.PSQL,
		"-h", tmpSock, "-p", strconv.Itoa(storeDefaultPort), "-d", paths.Database,
		"-X", "-v", "ON_ERROR_STOP=1", "-q"); merr != nil {
		return fail("installation_identity", fmt.Errorf("stamp database ownership marker: %v: %s", merr, strings.TrimSpace(stderr)))
	}
	add("installation_identity", true, fmt.Sprintf("stamped ownership marker installation_id=%s", installID))

	// Clean fast shutdown before publishing PGDATA atomically.
	if out, serr := runPGCmd(e.Ctx, nil, bins.PGCtl, "-D", stageDir, "-m", "fast", "-w", "-t", "30", "stop"); serr != nil {
		return fail("fast_shutdown", fmt.Errorf("stop private restore postmaster: %v: %s", serr, strings.TrimSpace(string(out))))
	}
	pgStopped = true
	add("fast_shutdown", true, "private restore postmaster stopped cleanly via fast shutdown")

	if err := checkStorePrivateDir(stageDir, uid); err != nil {
		return fail("publish", err)
	}
	if err := requireAbsentRestoreDest(into); err != nil {
		return fail("publish", err)
	}
	if err := os.Rename(stageDir, into); err != nil {
		return fail("publish", fmt.Errorf("publish restored PGDATA %s: %w", into, err))
	}
	cleanupStage = false
	if err := fsyncStorePath(parentDir); err != nil {
		return fail("publish", fmt.Errorf("fsync destination parent %s: %w", parentDir, err))
	}
	add("publish", true, fmt.Sprintf("published verified PGDATA to %s (0700)", into))

	res.RPOStatement = fmt.Sprintf(
		"logical dump restore covers exact MVCC snapshot at %s (%d table(s), %d row(s)); writes committed after that snapshot are not in this dump (use physical WAL/PITR via 'store recover' to replay archived WAL)",
		res.SnapshotCapturedAt.Format(time.RFC3339), res.ParityTablesChecked, res.ParityRowsChecked,
	)
	res.NextSteps = storeRestoreNextSteps(res, intoIsStore, paths.ArchiveDir, paths.BackupDir, witnessDir != "")
	res.OK = true
	return res, nil
}

// storeSameCanonicalPath reports whether a and b resolve to the same canonical
// path even when their leaf components do not exist yet and an ancestor is a
// symlink.
func storeSameCanonicalPath(a, b string) bool {
	return storePathWithin(a, b) && storePathWithin(b, a)
}

func collectPreservedOutsidePGDATA(paths storePaths, stateRoot, witnessDir string) []string {
	candidates := []string{
		paths.ConfigDir,
		paths.ClusterMetaPath(),
		filepath.Join(paths.ConfigDir, storeReopenJournalName),
		filepath.Join(stateRoot, "tap", "secret"),
		filepath.Join(stateRoot, "events", "cursor.key"),
	}
	if witnessDir != "" {
		candidates = append(candidates, witnessDir)
	}
	var present []string
	for _, p := range candidates {
		if _, err := os.Lstat(p); err == nil {
			present = append(present, p)
		}
	}
	return present
}

func storeRestoreNextSteps(res storeRestoreResult, intoIsStore bool, archiveDir, backupDir string, hasWitness bool) []string {
	var steps []string
	if intoIsStore {
		steps = append(steps,
			"keep all Quartermaster writers, ticker, executor, desk daemon, and tap services stopped",
			"confirm managed config in --config-dir (run `quartermaster store init` only if managed config files were lost; it preserves the restored PGDATA) and confirm keys outside PGDATA remain intact",
			"start PostgreSQL on a private local maintenance-only socket (listen_addresses='', archive_mode=off, admin-only peer HBA, TLS disabled)",
		)
	} else {
		steps = append(steps,
			fmt.Sprintf("start PostgreSQL on %s with a private local maintenance-only socket (listen_addresses='', archive_mode=off, admin-only peer HBA)", res.Into),
		)
	}
	if res.RestoredSchemaVersion != nil && *res.RestoredSchemaVersion > 0 {
		steps = append(steps,
			"fence the restored target before exposing any client: `quartermaster store reopen fence --reason \"live restore target\"`",
			"inspect state: `quartermaster store reopen status`"+condSuffix(hasWitness, " and `quartermaster store witness status`"),
		)
		if hasWitness {
			steps = append(steps,
				"if the logical dump is behind the independent authority witness and only sealed authority commits are missing, run `quartermaster store reopen replay-witness`",
				"verify authority continuity while still fenced (over the admin maintenance connection): `quartermaster store witness verify --by <operator>`",
			)
		}
		steps = append(steps,
			"verify and release the restore barrier: `quartermaster store reopen verify`, then `quartermaster store reopen release --barrier <id>`",
		)
	}
	if intoIsStore {
		steps = append(steps,
			"stop the maintenance postmaster cleanly (`pg_ctl -m fast stop`)",
		)
		if archiveDir != "" {
			steps = append(steps,
				fmt.Sprintf("preserve the pre-restore WAL archive (%s) and point managed config at a fresh dedicated --archive-dir before starting PostgreSQL (logical restore created a new Timeline 1 cluster whose segment 000000010000000000000001 would conflict with the old archive): `quartermaster store init --archive-dir <NEW_ARCHIVE_DIR> --backup-dir %s --force-config`", archiveDir, backupDir),
			)
		}
		steps = append(steps,
			"start `"+storePostgresService+"` with managed hba_file/ident_file (keeping Quartermaster services stopped)",
		)
		if hasWitness && res.RestoredSchemaVersion != nil && *res.RestoredSchemaVersion > 0 {
			steps = append(steps,
				"if authority remains STOPPED with continuity_proved=true, run `quartermaster store witness release --confirm-isolation --confirm-clock-config --confirm-indeterminate-owned --by <operator>` before starting Quartermaster services",
			)
		}
		steps = append(steps,
			"run `quartermaster store doctor --require-identity` (enforces durability, identity, and WAL archiving)",
			"review autonomy stop flag, breakers, and expired leases, restart services (`quartermaster ticker start`), and take a fresh `quartermaster store backup --tag post-restore` + `store restore-verify`"+condSuffix(archiveDir != "", " + `quartermaster store basebackup` on the new WAL archive"),
		)
	}
	return steps
}

func condSuffix(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}
