package postgres

import (
	"errors"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Even exact table parity cannot establish what reached a destination before
// the sender recorded a receipt. Neither case attempts a client retry or a
// delivery; assert refusal at the maintenance boundary and inspect its state.
func TestRestoreFloorsBarrierRefusesUnprovedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exact bool
	}{{"missing-key", false}, {"exact-tables", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := reopenCtx(t)
			e := opxSetup(t, OperationalOptions{})
			backup := pgDumpArchive(t, e.pg)
			if _, _, err := e.runs.CreateJob(ctx, store.JobSpec{Key: "once", Request: store.JobRequest{Verb: store.JobVerbStatus, By: "test"}}); err != nil {
				t.Fatal(err)
			}
			journal := newReopenJournal(t, e.pg)
			r := newTestReopener(t, e.admin, journal)
			if _, err := r.Fence(ctx, "quiesced source"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := r.RecordFrontier(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.exact {
				backup = pgDumpArchive(t, e.pg)
			}
			_, target := restoreInPlace(t, e.pg, backup)
			// Supply no independent recovery validator; only test the real
			// operational hook's own result, never a manufactured release.
			r, err := NewReopener(target, ReopenOptions{Journal: journal, Hooks: []RestoreHook{RestoreFloorsHook{}}, TapTokenTTL: reopenTestTapTTL})
			if err != nil {
				t.Fatal(err)
			}
			b, err := r.Fence(ctx, "private target")
			if err != nil {
				t.Fatal(err)
			}
			epoch := schemaEpoch(t, target)
			rep, err := r.Verify(ctx)
			if !errors.Is(err, ErrReopenRefused) || rep.OK || len(rep.Hooks) != 1 || rep.Hooks[0].OK {
				t.Fatalf("wanted refused floors verification; report=%+v err=%v", rep, err)
			}
			reason := rep.Hooks[0].Error
			if !strings.Contains(reason, errDeliveryUnproved.Error()) || strings.Contains(reason, "qm_core.jobs") == tc.exact {
				t.Fatalf("wrong reason for %s: %s", tc.name, reason)
			}
			if tc.exact && reason != errDeliveryUnproved.Error() {
				t.Fatalf("exact restored tables should pass operational parity: %s", reason)
			}
			if _, err := r.Release(ctx, b.ID); !errors.Is(err, ErrReopenRefused) {
				t.Fatalf("refused barrier release: %v", err)
			}
			st, err := r.Status(ctx)
			if err != nil || st.WritersAllowed || st.OpenBarrier == nil || schemaEpoch(t, target) != epoch {
				t.Fatalf("release changed a refused store: %+v (%v)", st, err)
			}
			want := int64(0)
			if tc.exact {
				want = 1
			}
			if n := countRows(t, target, `SELECT count(*) FROM qm_core.jobs WHERE client_key='once'`); n != want {
				t.Fatalf("repair must not fabricate or remove a key: jobs=%d want %d", n, want)
			}
		})
	}
}
