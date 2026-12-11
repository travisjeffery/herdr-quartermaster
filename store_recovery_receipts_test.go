package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestRestoreFloorsRegistered(t *testing.T) {
	n := 0
	for _, hook := range registeredStoreReopenHooks() {
		if _, ok := hook.(postgres.RestoreFloorsHook); ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("got %d operational floor validators; want exactly one", n)
	}
}

// End-to-end check through registeredStoreReopenHooks(): a held outbox intent
// at the restored frontier refuses reopen and lists the effect ID for operator
// action instead of releasing writers.
func TestStoreRecoveryReceiptsRefusesHeldOutboxInRegisteredHooks(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)
	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	c := &reopenCLIFixture{fx: fx, installs: initRes.InstallationID, osUser: u.Username, flags: []string{
		"--data-dir", fx.flags.dataDir, "--config-dir", fx.flags.configDir, "--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir, "--database", fx.flags.database, "--port", strconv.Itoa(fx.flags.port),
	}}
	ctx := context.Background()
	admin := c.admin(t)
	if _, err := admin.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := admin.EnsureIdentity(ctx, initRes.InstallationID, "lin-receipts-e2e"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)
	heldKey := postgres.OutboxIntentKey("digest/slack", "item-held", "needs_me", "hash-1", t0)
	effHeld := postgres.OutboxEffectID("digest/slack", "item-held", "needs_me", "hash-1", t0)
	if _, err := admin.Pool().Exec(ctx, `
		INSERT INTO qm_core.outbox_channel_cursors (channel, cursor, updated_at) VALUES ('intent:digest/slack', '', $1)`, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool().Exec(ctx, `
		INSERT INTO qm_core.outbox_ledger_entries (channel, item_id, last_reported_status, first_reported_at, last_reported_at, day_count, content_hash)
		VALUES ('intent:digest/slack', $2, 'needs_me', $1, $1, 1, 'hash-1')`, t0, heldKey); err != nil {
		t.Fatal(err)
	}
	admin.Close()

	var barrier postgres.Barrier
	if err := c.runJSON(t, &barrier, "fence", "--reason", "before restore"); err != nil {
		t.Fatalf("fence: %v", err)
	}
	var fr storeReopenFrontierResult
	if err := c.runJSON(t, &fr, "record-frontier"); err != nil {
		t.Fatalf("record-frontier: %v", err)
	}
	copyF, err := storeBackup(opsEnv, fx.flags, "frontier-held", c.osUser, false)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}

	fx.stopPG()
	if err := os.RemoveAll(fx.paths.PGData); err != nil {
		t.Fatal(err)
	}
	if _, err := storeInit(opsEnv, fx.flags, false); err != nil {
		t.Fatal(err)
	}
	fx.startPG(t)
	restoreAdmin := c.admin(t)
	if err := restoreAdmin.BootstrapRoles(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreAdmin.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
		t.Fatal(err)
	}
	if out, err := runPGCmd(ctx, nil, fx.bins.PGRestore, "-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
		"-U", c.osUser, "-d", fx.paths.Database, "--exit-on-error", "--single-transaction", copyF.Archive); err != nil {
		t.Fatalf("pg_restore: %v\n%s", err, out)
	}
	if err := c.runJSON(t, &barrier, "fence", "--reason", "private restore target"); err != nil {
		t.Fatal(err)
	}

	journal, err := postgres.OpenReopenJournal(filepath.Join(fx.flags.configDir, storeReopenJournalName), fx.paths.PGData)
	if err != nil {
		t.Fatal(err)
	}
	r, err := postgres.NewReopener(restoreAdmin, postgres.ReopenOptions{
		Journal: journal, Hooks: registeredStoreReopenHooks(), TapTokenTTL: tapTTL,
		VerifyEvidence: func(_ context.Context, _ pgx.Tx, in postgres.RestoreHookInput) error {
			if in.FrontierSHA256 != fr.SHA256 {
				return errors.New("fixture frontier mismatch")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.Verify(ctx)
	if !errors.Is(err, postgres.ErrReopenRefused) || rep.OK {
		t.Fatalf("registered hooks must refuse held outbox delivery: rep=%+v err=%v", rep, err)
	}
	joined := strings.Join(rep.Failures, "\n")
	want := "digest/slack/item-held effect=" + effHeld + " (held)"
	if !strings.Contains(joined, want) {
		t.Fatalf("expected held delivery in VerifyReport failures:\n%s", joined)
	}
	if _, err := r.Release(ctx, barrier.ID); !errors.Is(err, postgres.ErrReopenRefused) {
		t.Fatalf("release must stay refused while held delivery is unproved: %v", err)
	}
}
