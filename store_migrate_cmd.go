package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// storeMigrateCmd is `quartermaster store migrate`: apply the embedded SQL
// migrations a newer build ships to an initialized store, idempotently, the
// same way `store import` converges the schema before it stages data.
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
