package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubReceiptSource struct {
	receipts map[string]bool
	err      error
	calls    int
	seenIDs  []string
}

func (s *stubReceiptSource) OutboxReceipts(ids []string) (map[string]bool, error) {
	s.calls++
	s.seenIDs = append(s.seenIDs, ids...)
	if s.err != nil {
		return nil, s.err
	}
	return s.receipts, nil
}

func writePrivateFloorFile(t *testing.T, dir, name string, recs []OutboxDeliveryRecord) string {
	t.Helper()
	raw, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func insertOutboxEntry(t *testing.T, admin *DB, channel, itemID, status, hash string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	at = at.UTC().Truncate(time.Microsecond)
	if _, err := admin.Pool().Exec(ctx, `
		INSERT INTO qm_core.outbox_channel_cursors (channel, cursor, updated_at)
		VALUES ($1, '', $2)
		ON CONFLICT (channel) DO UPDATE SET updated_at = EXCLUDED.updated_at`, channel, at); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool().Exec(ctx, `
		INSERT INTO qm_core.outbox_ledger_entries
			(channel, item_id, last_reported_status, first_reported_at, last_reported_at, day_count, content_hash)
		VALUES ($1, $2, $3, $4, $4, 1, $5)`, channel, itemID, status, at, hash); err != nil {
		t.Fatal(err)
	}
}

func TestOutboxEffectIDAndLedgerDecode(t *testing.T) {
	at := time.Date(2026, 6, 15, 12, 34, 56, 789123456, time.FixedZone("EST", -5*3600))
	got := OutboxEffectID("digest/slack", "item-1", "needs_me", "hash-a", at)
	raw := strings.Join([]string{
		"outbox-effect/v1", "digest/slack", "item-1", "needs_me", "hash-a",
		"2026-06-15T17:34:56.789123Z",
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	want := hex.EncodeToString(sum[:])
	if got != want {
		t.Fatalf("OutboxEffectID = %s, want %s", got, want)
	}

	key := OutboxIntentKey("digest/slack", "item-1", "needs_me", "hash-a", at)
	if key != "item-1#"+want[:16] || outboxIntentItem(key) != "item-1" {
		t.Fatalf("intent key round-trip failed: key=%q item=%q", key, outboxIntentItem(key))
	}
	if outboxIntentItem("bare-item") != "bare-item" {
		t.Fatalf("bare intent item altered: %q", outboxIntentItem("bare-item"))
	}

	ctx := context.Background()
	e := opxSetup(t, OperationalOptions{})
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 123000, time.UTC)
	insertOutboxEntry(t, e.admin, "digest", "render-only", "needs_me", "h0", t0)
	insertOutboxEntry(t, e.admin, "desk", "item-desk", "needs_me", "h1", t0)
	insertOutboxEntry(t, e.admin, "digest/slack", "item-slack", "needs_me", "h2", t0)
	intentKey := OutboxIntentKey("digest/desktop", "item-held", "needs_me", "h3", t0)
	insertOutboxEntry(t, e.admin, "intent:digest/desktop", intentKey, "needs_me", "h3", t0)

	tx, err := e.admin.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	recs, err := ReadOutboxDeliveryRecords(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("got %d delivery records (want 3, excluding render-only digest): %+v", len(recs), recs)
	}
	if recs[0].Surface != "desk" || recs[0].State != OutboxDeliveryDelivered || recs[0].Evidence != OutboxEvidenceSenderLedger {
		t.Fatalf("desk record: %+v", recs[0])
	}
	if recs[1].Surface != "digest/desktop" || recs[1].ItemID != "item-held" || recs[1].State != OutboxDeliveryHeld || recs[1].Evidence != "" {
		t.Fatalf("held record: %+v", recs[1])
	}
	if recs[1].EffectID != OutboxEffectID("digest/desktop", "item-held", "needs_me", "h3", t0) {
		t.Fatalf("held effect id mismatch: %+v", recs[1])
	}
	if recs[2].Surface != "digest/slack" || recs[2].State != OutboxDeliveryDelivered {
		t.Fatalf("slack record: %+v", recs[2])
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO qm_core.outbox_ledger_entries
			(channel, item_id, last_reported_status, first_reported_at, last_reported_at, day_count, content_hash)
		VALUES ('intent:', 'broken', 'needs_me', $1, $1, 1, 'h4')`, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOutboxDeliveryRecords(ctx, tx); err == nil {
		t.Fatal("corrupt empty-surface intent row must fail closed")
	}
}

// Acceptance 3 (uncovered interval): deliveries committed after the backup are
// refused on behind-frontier restore, and an outside-PGDATA floor enumerates
// every uncovered delivery by surface, item, and effect ID in VerifyReport.
func TestRestoreFloorsOutboxUncoveredBehindFrontier(t *testing.T) {
	ctx := reopenCtx(t)
	e := opxSetup(t, OperationalOptions{})
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)

	insertOutboxEntry(t, e.admin, "desk", "item-pre", "needs_me", "h-pre", t0)
	backupAtT := pgDumpArchive(t, e.pg)

	tPost := t0.Add(time.Minute)
	insertOutboxEntry(t, e.admin, "digest/slack", "item-post", "needs_me", "h-post", tPost)
	heldKey := OutboxIntentKey("desk", "item-held", "needs_me", "h-held", tPost)
	insertOutboxEntry(t, e.admin, "intent:desk", heldKey, "needs_me", "h-held", tPost)

	// Export the source's delivery records outside PGDATA before restore.
	tx, err := e.admin.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	floorRecs, err := ReadOutboxDeliveryRecords(ctx, tx)
	_ = tx.Rollback(ctx)
	if err != nil || len(floorRecs) != 3 {
		t.Fatalf("ReadOutboxDeliveryRecords: len=%d err=%v", len(floorRecs), err)
	}
	floorDir := t.TempDir()
	floorPath := writePrivateFloorFile(t, floorDir, "outbox-floor.json", floorRecs)

	journal := newReopenJournal(t, e.pg)
	_ = fenceAndRecordFrontier(t, ctx, e.admin, journal)

	_, target := restoreInPlace(t, e.pg, backupAtT)
	effPost := OutboxEffectID("digest/slack", "item-post", "needs_me", "h-post", tPost)
	effHeld := OutboxEffectID("desk", "item-held", "needs_me", "h-held", tPost)

	t.Run("without external floor behind-frontier outbox still refuses", func(t *testing.T) {
		tr := newTestReopener(t, target, journal, RestoreFloorsHook{})
		if _, err := tr.Fence(ctx, "private target"); err != nil {
			t.Fatal(err)
		}
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || !strings.Contains(rep.Hooks[0].Error, "qm_core.outbox_ledger_entries") {
			t.Fatalf("expected outbox_ledger_entries mismatch: report=%+v err=%v", rep, err)
		}
	})

	t.Run("outside-PGDATA floor enumerates uncovered deliveries in VerifyReport", func(t *testing.T) {
		tr := newTestReopener(t, target, journal, RestoreFloorsHook{
			Deliveries: OutboxFloorEvidence{FloorPath: floorPath},
		})
		tb, err := tr.Fence(ctx, "private target")
		if err != nil {
			t.Fatal(err)
		}
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || rep.Hooks[0].OK {
			t.Fatalf("expected refused verification: report=%+v err=%v", rep, err)
		}
		msg := rep.Hooks[0].Error
		wantHeld := "desk/item-held effect=" + effHeld + " (uncovered_held)"
		wantPost := "digest/slack/item-post effect=" + effPost + " (uncovered_delivered)"
		if !strings.Contains(msg, wantHeld) || !strings.Contains(msg, wantPost) {
			t.Fatalf("missing uncovered deliveries in report:\n%s", msg)
		}
		if strings.Index(msg, wantHeld) > strings.Index(msg, wantPost) {
			t.Fatalf("uncovered deliveries not sorted deterministically:\n%s", msg)
		}
		if strings.Contains(msg, "item-pre") {
			t.Fatalf("covered pre-backup delivery must not be listed as uncovered:\n%s", msg)
		}
		if _, err := tr.Release(ctx, tb.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("release with uncovered deliveries must refuse: %v", err)
		}
	})

	t.Run("outside-PGDATA floor classifies receiver-confirmed uncovered held as uncovered_received and receiver-negative as safe", func(t *testing.T) {
		evConfirmed := OutboxFloorEvidence{
			FloorPath: floorPath,
			Receipts:  map[string]OutboxReceiptSource{"desk": &stubReceiptSource{receipts: map[string]bool{effHeld: true}}},
		}
		trConfirmed := newTestReopener(t, target, journal, RestoreFloorsHook{Deliveries: evConfirmed})
		rep, err := trConfirmed.Verify(ctx)
		wantRecv := "desk/item-held effect=" + effHeld + " (uncovered_received)"
		if !errors.Is(err, ErrReopenRefused) || !strings.Contains(rep.Hooks[0].Error, wantRecv) {
			t.Fatalf("expected uncovered_received in report: report=%+v err=%v", rep, err)
		}

		evNotSent := OutboxFloorEvidence{
			FloorPath: floorPath,
			Receipts:  map[string]OutboxReceiptSource{"desk": &stubReceiptSource{receipts: map[string]bool{effHeld: false}}},
		}
		trNotSent := newTestReopener(t, target, journal, RestoreFloorsHook{Deliveries: evNotSent})
		rep, err = trNotSent.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || strings.Contains(rep.Hooks[0].Error, "desk/item-held") || !strings.Contains(rep.Hooks[0].Error, effPost) {
			t.Fatalf("receiver-negative held should clear while uncovered delivered remains: report=%+v err=%v", rep, err)
		}
	})
}

// Acceptance 3 (held intents at frontier): a held intent:* row refuses reopen
// by default and enumerates its effect ID in VerifyReport; only a qualified
// receiver receipt source vouching for it allows release.
func TestRestoreFloorsOutboxHeldAndReceiptsAtFrontier(t *testing.T) {
	ctx := reopenCtx(t)
	src := startEphemeralPG(t, pgClusterOpts{})
	srcAdmin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	seed.task(t, "task-a")
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)

	seedAcquireLease(t, seed.ops, "deploy:svc", "lease-a", "task-a", t0)
	insertOutboxEntry(t, srcAdmin, "desk", "item-ok", "needs_me", "h-ok", t0)
	heldKey := OutboxIntentKey("digest/slack", "item-held", "needs_me", "h-held", t0)
	insertOutboxEntry(t, srcAdmin, "intent:digest/slack", heldKey, "needs_me", "h-held", t0)
	effHeld := OutboxEffectID("digest/slack", "item-held", "needs_me", "h-held", t0)

	journal := newReopenJournal(t, src)
	b := fenceAndRecordFrontier(t, ctx, srcAdmin, journal)
	dst, dstAdmin := restoreInPlace(t, src, pgDumpArchive(t, src))

	t.Run("default hook refuses and lists held intent", func(t *testing.T) {
		tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{})
		if _, err := tr.Fence(ctx, "private target"); err != nil {
			t.Fatal(err)
		}
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 {
			t.Fatalf("held intent must refuse: report=%+v err=%v", rep, err)
		}
		msg := rep.Hooks[0].Error
		want := "digest/slack/item-held effect=" + effHeld + " (held)"
		if !strings.Contains(msg, "1 delivery outcome(s) unproved") || !strings.Contains(msg, want) || strings.Contains(msg, "item-ok") {
			t.Fatalf("unexpected held report: %s", msg)
		}
		if _, err := tr.Release(ctx, b.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("release with unproved held intent must refuse: %v", err)
		}
		if n := countRows(t, dstAdmin, `SELECT fencing FROM qm_core.resource_leases WHERE resource='deploy:svc'`); n != 1 {
			t.Fatalf("refused release mutated fencing counter to %d", n)
		}
	})

	t.Run("partial or unreadable receiver evidence stays refused", func(t *testing.T) {
		partial := &stubReceiptSource{receipts: map[string]bool{}}
		tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{
			Deliveries: OutboxFloorEvidence{Receipts: map[string]OutboxReceiptSource{"digest/slack": partial}},
		})
		rep, err := tr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || partial.calls != 1 || !strings.Contains(rep.Hooks[0].Error, effHeld) {
			t.Fatalf("omitted receipt must keep held refused: report=%+v err=%v calls=%d", rep, err, partial.calls)
		}

		broken := &stubReceiptSource{err: errors.New("receiver unavailable")}
		trBroken := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{
			Deliveries: OutboxFloorEvidence{Receipts: map[string]OutboxReceiptSource{"digest/slack": broken}},
		})
		rep, err = trBroken.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || !strings.Contains(rep.Hooks[0].Error, "delivery evidence unavailable") {
			t.Fatalf("unreadable receiver must fail closed: report=%+v err=%v", rep, err)
		}
	})

	t.Run("qualified receiver vouching for held effect releases and raises floors", func(t *testing.T) {
		vouched := &stubReceiptSource{receipts: map[string]bool{effHeld: true}}
		tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{
			Deliveries: OutboxFloorEvidence{Receipts: map[string]OutboxReceiptSource{"digest/slack": vouched}},
		})
		if rep, err := tr.Verify(ctx); err != nil || !rep.OK {
			t.Fatalf("Verify with vouched receipt: report=%+v err=%v", rep, err)
		}
		if _, err := tr.Release(ctx, b.ID); err != nil {
			t.Fatalf("Release with vouched receipt: %v", err)
		}
		ops := NewOpsStore(dst.openRole(t, RoleApp), OperationalOptions{})
		if next, err := ops.NextLeaseFence(ctx, "deploy:svc"); err != nil || next < 3 {
			t.Fatalf("post-release fencing = %d (%v), want >= 3", next, err)
		}
	})
}

func TestRestoreFloorsOutboxSettledAtFrontierReleases(t *testing.T) {
	ctx := reopenCtx(t)
	src := startEphemeralPG(t, pgClusterOpts{})
	srcAdmin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	seed.task(t, "task-a")
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)

	seedAcquireLease(t, seed.ops, "deploy:svc", "lease-a", "task-a", t0)
	insertOutboxEntry(t, srcAdmin, "digest", "render-only", "needs_me", "h0", t0)
	insertOutboxEntry(t, srcAdmin, "desk", "item-1", "v2", "h2", t0.Add(time.Minute))
	insertOutboxEntry(t, srcAdmin, "digest/slack", "item-2", "v1", "h1", t0)

	// Earlier v1 delivery in an append-only floor is superseded by v2 at t0+1m.
	olderFloor := []OutboxDeliveryRecord{{
		Surface: "desk", ItemID: "item-1", Status: "v1", ContentHash: "h1",
		EffectID: OutboxEffectID("desk", "item-1", "v1", "h1", t0),
		State:    OutboxDeliveryDelivered, Evidence: OutboxEvidenceSenderLedger, At: t0,
	}}

	journal := newReopenJournal(t, src)
	b := fenceAndRecordFrontier(t, ctx, srcAdmin, journal)
	dst, dstAdmin := restoreInPlace(t, src, pgDumpArchive(t, src))

	tr := newTestReopener(t, dstAdmin, journal, RestoreFloorsHook{
		Deliveries: OutboxFloorEvidence{Records: olderFloor},
	})
	if _, err := tr.Fence(ctx, "private target"); err != nil {
		t.Fatal(err)
	}
	if rep, err := tr.Verify(ctx); err != nil || !rep.OK {
		t.Fatalf("settled exact-frontier restore must verify: report=%+v err=%v", rep, err)
	}
	if _, err := tr.Release(ctx, b.ID); err != nil {
		t.Fatalf("settled exact-frontier restore must release: %v", err)
	}
	if n := countRows(t, dstAdmin, `SELECT count(*) FROM qm_core.outbox_ledger_entries WHERE channel='digest/slack' AND item_id='item-2'`); n != 1 {
		t.Fatalf("restored outbox ledger row must stay intact: count=%d", n)
	}
	ops := NewOpsStore(dst.openRole(t, RoleApp), OperationalOptions{})
	if next, err := ops.NextLeaseFence(ctx, "deploy:svc"); err != nil || next < 3 {
		t.Fatalf("post-release fencing = %d (%v), want >= 3", next, err)
	}
}

func TestOutboxFloorFileFailClosed(t *testing.T) {
	ctx := reopenCtx(t)
	e := opxSetup(t, OperationalOptions{})
	journal := newReopenJournal(t, e.pg)
	_ = fenceAndRecordFrontier(t, ctx, e.admin, journal)
	dst, target := restoreInPlace(t, e.pg, pgDumpArchive(t, e.pg))
	trBase := newTestReopener(t, target, journal, RestoreFloorsHook{})
	if _, err := trBase.Fence(ctx, "private target"); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	t0 := time.Date(2026, 6, 15, 18, 0, 0, 0, time.UTC)

	insidePG := writePrivateFloorFile(t, dst.pgData, "floor.json", []OutboxDeliveryRecord{})
	worldReadable := writePrivateFloorFile(t, dir, "world.json", []OutboxDeliveryRecord{})
	if err := os.Chmod(worldReadable, 0o644); err != nil {
		t.Fatal(err)
	}
	good := writePrivateFloorFile(t, dir, "good.json", []OutboxDeliveryRecord{})
	symPath := filepath.Join(dir, "sym.json")
	if err := os.Symlink(good, symPath); err != nil {
		t.Fatal(err)
	}
	nullFile := filepath.Join(dir, "null.json")
	if err := os.WriteFile(nullFile, []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badEffect := writePrivateFloorFile(t, dir, "bad-effect.json", []OutboxDeliveryRecord{{
		Surface: "desk", ItemID: "item-1", Status: "s", ContentHash: "h",
		EffectID: strings.Repeat("0", 64), State: OutboxDeliveryDelivered, At: t0,
	}})

	for name, path := range map[string]string{
		"inside-pgdata":  insidePG,
		"world-readable": worldReadable,
		"symlink":        symPath,
		"missing":        filepath.Join(dir, "missing.json"),
		"null-json":      nullFile,
		"bad-effect-id":  badEffect,
		"relative":       "relative-floor.json",
	} {
		t.Run(name, func(t *testing.T) {
			tr := newTestReopener(t, target, journal, RestoreFloorsHook{
				Deliveries: OutboxFloorEvidence{FloorPath: path},
			})
			rep, err := tr.Verify(ctx)
			if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || !strings.Contains(rep.Hooks[0].Error, "delivery evidence unavailable") {
				t.Fatalf("%s must fail closed: report=%+v err=%v", name, rep, err)
			}
		})
	}
}
