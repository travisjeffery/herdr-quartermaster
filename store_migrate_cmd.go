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
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// storeMigrateCmd is `quartermaster store migrate`: apply the embedded SQL
// migrations a newer build ships to an initialized store, idempotently.
func storeMigrateCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	fs := flag.NewFlagSet("store migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")
	haveBackup := fs.Bool("i-have-a-backup", false, "apply the plain-store migration (11) without a recent store backup in the backup dir")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store migrate: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store migrate takes no positional arguments, got %q", pos)
	}
	paths, installID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return err
	}
	db, err := openImportPostgresDB(e.Ctx, paths, installID, strings.TrimSpace(*userFlag), false)
	if err != nil {
		return err
	}
	defer db.Close()
	if !*haveBackup {
		if err := requireBackupBeforePlainStore(e, db, paths.BackupDir); err != nil {
			return err
		}
	}
	res, err := db.Migrate(e.Ctx)
	if err != nil {
		return fmt.Errorf("store migrate: %w", err)
	}
	if *asJSON {
		return json.NewEncoder(e.Stdout).Encode(res)
	}
	if len(res.Applied) == 0 {
		_, err = fmt.Fprintf(e.Stdout, "store is current at migration %d\n", res.CurrentVersion)
		return err
	}
	_, err = fmt.Fprintf(e.Stdout, "applied migrations %v; store is now at %d\n", res.Applied, res.CurrentVersion)
	return err
}

// plainStoreMigration is the migration that drops the authority layer and
// its data (qm_auth); storeMigrateBackupWindow is how recent a backup must be
// before store migrate applies it.
const (
	plainStoreMigration      = 11
	storeMigrateBackupWindow = 24 * time.Hour
)

// requireBackupBeforePlainStore refuses to apply the plain-store migration to
// a store that has data (some migrations applied) unless the backup dir holds
// a complete `store backup` (archive, .sha256 and .parity.json) taken within
// storeMigrateBackupWindow.
func requireBackupBeforePlainStore(e storeOpsEnv, db *postgres.DB, backupDir string) error {
	applied, err := db.AppliedMigrations(e.Ctx)
	if err != nil || len(applied) == 0 {
		return nil // a fresh store has nothing to lose
	}
	head := 0
	for _, m := range applied {
		head = max(head, m.Version)
	}
	return plainStoreBackupCheck(e.Now(), head, backupDir)
}

// plainStoreBackupCheck is requireBackupBeforePlainStore for a store at
// migration head.
func plainStoreBackupCheck(now time.Time, head int, backupDir string) error {
	if head == 0 || head >= plainStoreMigration {
		return nil
	}
	newest, ok := newestCompleteStoreBackup(backupDir)
	if ok && now.Sub(newest.timestamp) <= storeMigrateBackupWindow {
		return nil
	}
	have := "none"
	if ok {
		have = newest.name + " (" + newest.timestamp.Format(time.RFC3339) + ")"
	}
	return fmt.Errorf("store migrate: migration %d drops the qm_auth schema and the qm_authority role; take `quartermaster store backup --tag pre-plain-store` first (newest complete backup in %s: %s; need one from the last %s), or pass --i-have-a-backup",
		plainStoreMigration, backupDir, have, storeMigrateBackupWindow)
}

// newestCompleteStoreBackup returns the newest `store backup` archive in dir
// that has its .sha256 and .parity.json companions.
func newestCompleteStoreBackup(dir string) (parsedBackupFile, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return parsedBackupFile{}, false
	}
	var best parsedBackupFile
	found := false
	for _, ent := range entries {
		pb, ok := parseBackupFileName(ent.Name())
		if !ok || !ent.Type().IsRegular() {
			continue
		}
		complete := true
		for _, ext := range []string{".sha256", ".parity.json"} {
			if fi, err := os.Lstat(filepath.Join(dir, ent.Name()+ext)); err != nil || !fi.Mode().IsRegular() {
				complete = false
			}
		}
		if complete && (!found || pb.timestamp.After(best.timestamp)) {
			best, found = pb, true
		}
	}
	return best, found
}

// resolveImportStorePaths resolves the store paths and the expected
// installation ID from the cluster metadata.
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
