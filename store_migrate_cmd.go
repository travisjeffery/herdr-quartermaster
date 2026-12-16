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

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// storeMigrateCmd is `quartermaster store migrate`: apply the embedded SQL
// migrations a newer build ships to an initialized store, idempotently.
func storeMigrateCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	fs := flag.NewFlagSet("store migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)
	userFlag := fs.String("user", "", "explicit PostgreSQL connection role")
	asJSON := fs.Bool("json", false, "emit JSON output")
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
