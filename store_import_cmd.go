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

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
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
// Helpers: store path resolution, fail-closed Postgres Open, legacy bd reader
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

// buildLegacyBeadsReader returns a strictly read-only `bd --readonly` reader
// for one-shot imports and divergence checks against archived .beads/ snapshots.
func buildLegacyBeadsReader(_ context.Context, beadsDir string, allowAmbientEnv bool) importer.BeadsReader {
	return importer.NewLegacyBDBeadsReader(beadsDir, "", !allowAmbientEnv)
}
