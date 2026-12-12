package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// TestOutboxCrashExactlyOnceOnPostgres repeats the crash matrix with the
// Postgres store backend, on a private ephemeral cluster (Unix socket in a
// short temp dir, no TCP, no ambient PG* settings): each helper process is
// SIGKILLed at its stage and the next passes must not deliver again.
func TestOutboxCrashExactlyOnceOnPostgres(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir: fx.paths.SocketDir, Port: fx.paths.Port, Database: fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID, ExpectedPGData: fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-outbox-crash"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	beadsDir := filepath.Join(fx.root, "legacy-beads")
	for _, d := range []string{cfgDir, beadsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, beadsDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	if _, ok, err := openRuntimePG(ctx); err != nil || !ok {
		t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
	}

	for _, tc := range outboxCrashStages {
		t.Run(tc.stage, func(t *testing.T) {
			item := "item-b2-" + tc.stage
			counter := filepath.Join(t.TempDir(), "inert-counter.json")
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+fx.stateDir, "QM_OUTBOX_CRASH_CONFIG="+cfgDir,
				"QM_OUTBOX_CRASH_STAGE="+tc.stage, "QM_OUTBOX_CRASH_COUNTER="+counter, "QM_OUTBOX_CRASH_ITEM="+item)
			checkOutboxAfterCrash(t, counter, item, tc.wantDeliveries, tc.wantHeld)
		})
	}

	// The digest, killed at each stage of its desktop and slack passes.
	var baseline map[string]int
	t.Run("digest/crash-free-baseline", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir()) // legacy files, apart from the shared cluster
		baseline = digestCrashFreeCalls(t)
	})
	for _, tc := range outboxDigestCrashStages {
		t.Run("digest/"+tc.name, func(t *testing.T) {
			resetDigestOutbox(t)
			seedDigestBaseline(t)
			sinks := t.TempDir()
			runOutboxCrashHelper(t, "QM_OUTBOX_CRASH_STATE="+fx.stateDir, "QM_OUTBOX_CRASH_CONFIG="+cfgDir,
				"QM_OUTBOX_CRASH_STAGE="+tc.stage, fmt.Sprintf("QM_OUTBOX_CRASH_NTH=%d", tc.nth),
				"QM_OUTBOX_CRASH_COUNTER="+sinks, "QM_OUTBOX_CRASH_MODE=digest")
			checkDigestAfterCrash(t, sinks, tc.heldOn, baseline)
		})
	}

	// The intents and receipts live in Postgres, not in a state-dir file.
	if _, err := os.Stat(outboxLedgerPath()); !os.IsNotExist(err) {
		t.Fatalf("outbox ledger file exists under the Postgres backend: %v", err)
	}
	rows := fx.execSQL(t, `SELECT channel || ' ' || item_id FROM qm_core.outbox_ledger_entries ORDER BY 1`)
	for _, tc := range outboxCrashStages {
		want := "desk item-b2-" + tc.stage
		if tc.wantHeld {
			want = "intent:desk item-b2-" + tc.stage
		}
		if !strings.Contains(rows, want) {
			t.Errorf("qm_core.outbox_ledger_entries missing %q:\n%s", want, rows)
		}
	}
}

// resetDigestOutbox drops every digest channel and intent from the ledger so
// each digest crash case on the shared cluster starts clean.
func resetDigestOutbox(t *testing.T) {
	t.Helper()
	if err := withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		for ch := range l.Channels {
			if outboxChannelMatches(strings.TrimPrefix(ch, outboxIntentChannelPrefix), OutboxSurfaceDigest) {
				delete(l.Channels, ch)
			}
		}
		return saveOutboxLedgerLocked(l)
	}); err != nil {
		t.Fatal(err)
	}
}
