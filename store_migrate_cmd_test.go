package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestStoreMigrateAppliesPendingMigrationsIdempotently(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if _, err := storeInit(env, fx.flags, false); err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	args := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}
	migrations, err := postgres.LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	latest := migrations[len(migrations)-1].Version

	var first bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &first, Stderr: &bytes.Buffer{}}, append([]string{"migrate", "--json"}, args...)); err != nil {
		t.Fatalf("store migrate: %v\n%s", err, first.String())
	}
	var res postgres.MigrateResult
	if err := json.Unmarshal(first.Bytes(), &res); err != nil {
		t.Fatalf("parse: %v\n%s", err, first.String())
	}
	if res.CurrentVersion != latest || len(res.Applied) != len(migrations) {
		t.Fatalf("first migrate = %+v, want all %d applied up to %d", res, len(migrations), latest)
	}
	if out := strings.TrimSpace(fx.execSQL(t, "SELECT to_regclass('qm_core.activity_events') IS NOT NULL;")); !strings.Contains(out, "t") {
		t.Fatalf("activity_events missing after migrate: %q", out)
	}

	var again bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &again, Stderr: &bytes.Buffer{}}, append([]string{"migrate"}, args...)); err != nil {
		t.Fatalf("second store migrate: %v\n%s", err, again.String())
	}
	if !strings.Contains(again.String(), "store is current at migration "+strconv.Itoa(latest)) {
		t.Fatalf("second migrate output = %q", again.String())
	}
}
