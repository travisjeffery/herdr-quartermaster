package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestStoreReopenCLIUsageAndValidation(t *testing.T) {
	var out bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"reopen", "help"}); err != nil {
		t.Fatalf("store reopen help: %v", err)
	}
	for _, want := range []string{"store reopen status", "record-frontier", "release [options] --barrier ID"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil || !strings.Contains(out.String(), "store reopen status|fence") {
		t.Fatalf("store help must list reopen: %v\n%s", err, out.String())
	}
	if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"reopen", "bogus"}); err == nil || !strings.Contains(err.Error(), "unknown store reopen subcommand") {
		t.Fatalf("unknown subcommand: %v", err)
	}
	if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"reopen", "release"}); err == nil || !strings.Contains(err.Error(), "--barrier ID is required") {
		t.Fatalf("release without --barrier: %v", err)
	}
	if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"nope"}); err == nil || !strings.Contains(err.Error(), "unknown store subcommand") {
		t.Fatalf("unknown store subcommand: %v", err)
	}
}

// The release self-check refuses a release whose epoch would let an earlier
// cursor through, and passes for a rotated one.
func TestStoreReopenCursorSelfCheck(t *testing.T) {
	in := postgres.RestoreHookInput{
		Frontier:             postgres.Frontier{EventLineage: "lin-a", EventEpoch: "ep-a", EventsMaxSeq: 40},
		PreviousEventLineage: "lin-a",
		PreviousEventEpoch:   "ep-a",
		EventLineage:         "lin-a",
		EventEpoch:           "ep-rb01",
		EventsHighWater:      40,
		Now:                  time.Now(),
	}
	if err := checkPreReleaseCursorsRefused(in); err != nil {
		t.Fatalf("rotated epoch must pass the self-check: %v", err)
	}
	in.EventEpoch = "ep-a"
	if err := checkPreReleaseCursorsRefused(in); err == nil {
		t.Fatal("an unrotated epoch must fail the self-check")
	}
	in.EventEpoch = ""
	if err := checkPreReleaseCursorsRefused(in); err == nil {
		t.Fatal("a missing epoch must fail the self-check")
	}
}

type reopenCLIFixture struct {
	fx       *ephemeralPGFixture
	installs string
	osUser   string
	flags    []string
}

func (c *reopenCLIFixture) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, append(append([]string{"reopen"}, args...), c.flags...))
	return out.String(), err
}

func (c *reopenCLIFixture) runJSON(t *testing.T, v any, args ...string) error {
	t.Helper()
	out, err := c.run(t, append(args, "--json")...)
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if jerr := json.Unmarshal([]byte(out), &env); jerr != nil {
		t.Fatalf("store reopen %v --json: bad output %q (err %v)", args, out, err)
	}
	if v != nil && len(env.Result) > 0 {
		if jerr := json.Unmarshal(env.Result, v); jerr != nil {
			t.Fatalf("decode %v result: %v", args, jerr)
		}
	}
	if err != nil && env.Error != "" {
		return fmt.Errorf("%w: %s", err, env.Error)
	}
	return err
}

func (c *reopenCLIFixture) admin(t *testing.T) *postgres.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := postgres.Open(ctx, postgres.Config{
		SocketDir: c.fx.paths.SocketDir, Port: c.fx.paths.Port, Database: c.fx.paths.Database,
		ExpectedInstallationID: c.installs, ExpectedPGData: c.fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func runtimeEvents(t *testing.T) *postgres.EventStore {
	t.Helper()
	rt, ok, err := openRuntimePG(context.Background())
	if err != nil || !ok {
		t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
	}
	return rt.events
}

func appendRuntimeEvent(t *testing.T, text string) store.ProtocolEvent {
	t.Helper()
	ev, err := runtimeEvents(t).Append(context.Background(), store.ProtocolEvent{Kind: store.EventKindRunCreated, Text: text})
	if err != nil {
		t.Fatalf("append %s: %v", text, err)
	}
	return ev
}

func cursorBounds(b store.EventBounds) EventCursorBounds {
	return EventCursorBounds{Lineage: b.Lineage, Epoch: b.Epoch, FloorSeq: b.FloorSeq, HighWater: b.HighWater}
}

// AC1 end to end through the CLI and the runtime: a backup at T, writes and a
// consumer cursor after it, fence and frontier, loss of PGDATA, recovery of a
// copy taken at the frontier, verify and release. The cursor minted after the
// backup is refused as expired even once new writes pass its position, the
// runtime's writers stay out until release, and autonomy and tap nonces fail
// closed afterwards. Every store and key here is synthetic and private.
func TestStoreReopenCLIRestoreEndToEnd(t *testing.T) {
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
	if _, err := admin.EnsureIdentity(ctx, initRes.InstallationID, "lin-reopen-e2e"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	admin.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv(storeBackendEnv, "")
	cfgBody := fmt.Sprintf("[store]\nbackend = %q\ndata_dir = %q\npgdata = %q\nconfig_dir = %q\nbackup_dir = %q\nsocket_dir = %q\ndatabase = %q\nport = %d\n",
		storeBackendPG, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Healthy runtime: writes before the backup.
	for i := range 3 {
		appendRuntimeEvent(t, fmt.Sprintf("before backup %d", i))
	}
	if autonomyStopped() {
		t.Fatal("autonomy must run on the healthy store")
	}
	if _, err := storeBackup(opsEnv, fx.flags, "before-writes", "", false); err != nil {
		t.Fatalf("backup at T: %v", err)
	}

	// Acknowledged writes after the backup, and a consumer cursor at the head.
	var last store.ProtocolEvent
	for i := range 3 {
		last = appendRuntimeEvent(t, fmt.Sprintf("after backup %d", i))
	}
	b1, err := runtimeEvents(t).Bounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	scope := CursorScope{PrincipalID: "device:synthetic", Projection: "device", StreamKind: "events", Sort: "seq_asc"}
	now := time.Now()
	cursor, _, err := sealEventCursor(key, scope, cursorBounds(b1), last.Seq, "", now, cursorMaxTTL, time.Time{})
	if err != nil {
		t.Fatalf("seal cursor: %v", err)
	}
	if _, err := openEventCursor(key, cursor, scope, cursorBounds(b1), now); err != nil {
		t.Fatalf("cursor must be valid before the failure: %v", err)
	}

	// Fence, record the frontier, and take the copy recovery will reach.
	var barrier postgres.Barrier
	if err := c.runJSON(t, &barrier, "fence", "--reason", "before failure"); err != nil {
		t.Fatalf("fence: %v", err)
	}
	closeRuntimeStores()
	if _, _, err := openRuntimePG(ctx); !strings.Contains(fmt.Sprint(err), "53300") {
		t.Fatalf("the server must reject the runtime before admission, got %v", err)
	}
	if !autonomyStopped() {
		t.Fatal("a fenced runtime must read autonomy as stopped")
	}
	var fr storeReopenFrontierResult
	if err := c.runJSON(t, &fr, "record-frontier"); err != nil {
		t.Fatalf("record-frontier: %v", err)
	}
	if fr.Frontier.EventsMaxSeq != last.Seq || fr.Frontier.BarrierID != barrier.ID {
		t.Fatalf("frontier %+v, want events through %d under %s", fr.Frontier, last.Seq, barrier.ID)
	}
	copyF, err := storeBackup(opsEnv, fx.flags, "frontier", c.osUser, false)
	if err != nil {
		t.Fatalf("backup at the frontier: %v", err)
	}

	// PGDATA is lost. A new cluster is initialized from the retained config
	// and the copy is restored into it.
	fx.stopPG()
	closeRuntimeStores()
	if err := os.RemoveAll(fx.paths.PGData); err != nil {
		t.Fatal(err)
	}
	if res, err := storeInit(opsEnv, fx.flags, false); err != nil || res.InstallationID != initRes.InstallationID {
		t.Fatalf("re-init: %+v %v", res, err)
	}
	fx.startPG(t)
	restoreAdmin := c.admin(t)
	if err := restoreAdmin.BootstrapRoles(ctx); err != nil {
		t.Fatalf("bootstrap roles: %v", err)
	}
	if _, err := restoreAdmin.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
		t.Fatal(err)
	}
	restoreCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if out, err := runPGCmd(restoreCtx, nil, fx.bins.PGRestore, "-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port),
		"-U", c.osUser, "-d", fx.paths.Database, "--exit-on-error", "--single-transaction", copyF.Archive); err != nil {
		t.Fatalf("pg_restore: %v\n%s", err, out)
	}

	// Writers stay out of the restored store.
	if _, _, err := openRuntimePG(ctx); !errors.Is(err, postgres.ErrRestoreBarrier) {
		t.Fatalf("writers must be fenced on the restored store, got %v", err)
	}
	var st postgres.ReopenStatus
	if err := c.runJSON(t, &st, "status"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.WritersAllowed || st.IncarnationMatches || st.OpenBarrier == nil || st.OpenBarrier.ID != barrier.ID || st.Frontier == nil || !st.Frontier.Fresh {
		t.Fatalf("status of the restored store: %+v", st)
	}
	human, err := c.run(t, "status")
	if err != nil || !strings.Contains(human, "writer gate:     FENCED") || !strings.Contains(human, "fresh") {
		t.Fatalf("human status: %v\n%s", err, human)
	}

	if err := c.runJSON(t, &barrier, "fence", "--reason", "private restore target"); err != nil {
		t.Fatal(err)
	}
	var rep postgres.VerifyReport
	if err := c.runJSON(t, &rep, "verify"); err == nil || rep.OK || rep.State != postgres.BarrierRefused || len(rep.Failures) == 0 || strings.Contains(strings.Join(rep.Failures, ";"), "evidence validator unavailable") {
		t.Fatalf("CLI must keep writers fenced without independent validation: %v %+v", err, rep)
	}
	// Qualify the transaction against the fixture's independent post-backup
	// acknowledgment. This is not production physical/witness evidence.
	journal, err := postgres.OpenReopenJournal(filepath.Join(fx.flags.configDir, storeReopenJournalName), fx.paths.PGData)
	if err != nil {
		t.Fatal(err)
	}
	r, err := postgres.NewReopener(restoreAdmin, postgres.ReopenOptions{
		Journal: journal, Hooks: registeredStoreReopenHooks(), TapTokenTTL: tapTTL,
		VerifyEvidence: func(_ context.Context, _ pgx.Tx, in postgres.RestoreHookInput) error {
			if in.Frontier.EventsMaxSeq != last.Seq || in.Frontier.EventsMaxEventID != last.ID || in.FrontierSHA256 != fr.SHA256 {
				return errors.New("fixture acknowledgment mismatch")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Release(ctx, barrier.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.runJSON(t, &st, "status"); err != nil || !st.WritersAllowed || st.LastReleased == nil || st.LastReleased.ReleaseReport == nil {
		t.Fatalf("status after release: %v %+v", err, st)
	}
	if hooks := st.LastReleased.ReleaseReport.Hooks; !slices.Contains(hooks, "event_cursor_refusal") || !slices.Contains(hooks, "restore_floors") {
		t.Fatalf("expected event_cursor_refusal and restore_floors hooks to run: %v", hooks)
	}

	// Writers are back. New writes pass the cursor's position, and the cursor
	// is still refused: only the epoch refuses it, since its position is now
	// inside the high water.
	closeRuntimeStores()
	for i := range 3 {
		appendRuntimeEvent(t, fmt.Sprintf("after release %d", i))
	}
	b2, err := runtimeEvents(t).Bounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b2.HighWater <= last.Seq || b2.Epoch == b1.Epoch || b2.Lineage != b1.Lineage {
		t.Fatalf("bounds after release %+v, before %+v", b2, b1)
	}
	_, err = openEventCursor(key, cursor, scope, cursorBounds(b2), time.Now())
	var qe *qmpError
	if !errors.As(err, &qe) || qe.Code != qmpCursorExpired {
		t.Fatalf("the cursor minted after the backup must be refused as expired, got %v", err)
	}
	if !time.Now().Before(now.Add(cursorMaxTTL)) {
		t.Fatal("fixture cursor reached its TTL")
	}

	// Autonomy and tap nonces fail closed on the runtime paths.
	if !autonomyStopped() {
		t.Fatal("autonomy must be stopped after release")
	}
	n := time.Now()
	if spent, err := consumeTapNonce("synthetic-minted-before-release", n.Add(tapTTL-time.Minute), n); err != nil || !spent {
		t.Fatalf("a tap token minted before the release must be refused: spent=%v err=%v", spent, err)
	}
	later := n.Add(tapTTL + postgres.DefaultTapClockSkew + 5*time.Minute)
	if spent, err := consumeTapNonce("synthetic-minted-later", later, n); err != nil || spent {
		t.Fatalf("a tap token minted after the window must be accepted: spent=%v err=%v", spent, err)
	}

	// A second release is a no-op, and a fresh healthy restart opens no barrier.
	if _, err := c.run(t, "release", "--barrier", barrier.ID); err != nil {
		t.Fatalf("repeated release: %v", err)
	}
	fx.stopPG()
	closeRuntimeStores()
	fx.startPG(t)
	appendRuntimeEvent(t, "after restart")
	b3, err := runtimeEvents(t).Bounds(ctx)
	if err != nil || b3.Epoch != b2.Epoch {
		t.Fatalf("a healthy restart must keep the epoch: %+v %v", b3, err)
	}
}

// TestStoreReopenCustomLineageWitnessFromConfig verifies that enrolling a
// witness via `store witness init` preserves a custom/event-log
// qm_core.store_identity.history_lineage (such as one imported from a legacy
// event log), that `store reopen` resolves [store] authority_witness_dir from
// config.toml when QUARTERMASTER_AUTHORITY_WITNESS_DIR is unset, and that
// fenced maintenance verification passes for an exact-frontier restore and
// refuses when restored behind the witness.
func TestStoreReopenCustomLineageWitnessFromConfig(t *testing.T) {
	clearWitnessOperatorEnv(t)
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	const customLineage = "lin-39468d1bf8a65c50"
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
	cliFlags := []string{
		"--data-dir", fx.flags.dataDir, "--pgdata", fx.paths.PGData,
		"--config-dir", fx.flags.configDir, "--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir, "--database", fx.flags.database, "--port", strconv.Itoa(fx.flags.port),
	}
	c := &reopenCLIFixture{fx: fx, installs: initRes.InstallationID, osUser: u.Username, flags: cliFlags}
	ctx := context.Background()
	admin := c.admin(t)
	if _, err := admin.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := admin.EnsureIdentity(ctx, initRes.InstallationID, customLineage); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	admin.Close()

	// Pick an independent device for the witness when the host has one so we
	// exercise the strict zero-override VerifyAuthorityFrontier path.
	witnessEnv := &authorityWitnessTestEnv{fx: fx, witnessDir: filepath.Join(fx.root, "wit")}
	independent := witnessEnv.useIndependentWitnessDir(t)
	prevAllowSame := authorityWitnessAllowSameDevice
	authorityWitnessAllowSameDevice = !independent
	t.Cleanup(func() { authorityWitnessAllowSameDevice = prevAllowSame })

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	repoDir := filepath.Join(fx.root, "repo")
	for _, d := range []string{cfgDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
	cfgBody := fmt.Sprintf(`repo = %q
operator = "alice"

[repos]
app = %q

[repo_prefixes]
app = "rp"

[store]
backend = %q
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
authority_witness_dir = %q
`, repoDir, repoDir, storeBackendPG, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir,
		fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port, witnessEnv.witnessDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	witnessEnv.cfg = cfg

	// Enroll witness through the operator CLI and verify custom lineage parity.
	var wInit storeWitnessInitResult
	if err := witnessEnv.runWitnessJSON(t, &wInit, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err != nil {
		t.Fatalf("store witness init: %v", err)
	}
	if wInit.HistoryLineage != customLineage {
		t.Fatalf("enrolled witness history_lineage = %q, want %q", wInit.HistoryLineage, customLineage)
	}
	// Seal two closes: backup1 captures after t1, backup2 captures at the frontier after t2.
	t1 := witnessEnv.create(t, "closed before older dump")
	t2 := witnessEnv.create(t, "closed at frontier")
	if err := witnessEnv.close(t1); err != nil {
		t.Fatalf("close %s: %v", t1, err)
	}
	olderDump, err := storeBackup(opsEnv, fx.flags, "before-t2", c.osUser, false)
	if err != nil {
		t.Fatalf("older backup: %v", err)
	}
	if err := witnessEnv.close(t2); err != nil {
		t.Fatalf("close %s: %v", t2, err)
	}

	// Fence, record frontier, and take exact-frontier backup.
	var barrier postgres.Barrier
	if err := c.runJSON(t, &barrier, "fence", "--reason", "lineage parity restore drill"); err != nil {
		t.Fatalf("fence: %v", err)
	}
	closeRuntimeStores()
	var fr storeReopenFrontierResult
	if err := c.runJSON(t, &fr, "record-frontier"); err != nil {
		t.Fatalf("record-frontier: %v", err)
	}
	if fr.Frontier.HistoryLineage != customLineage {
		t.Fatalf("recorded frontier history_lineage = %q, want %q", fr.Frontier.HistoryLineage, customLineage)
	}
	exactDump, err := storeBackup(opsEnv, fx.flags, "exact-frontier", c.osUser, false)
	if err != nil {
		t.Fatalf("exact backup: %v", err)
	}

	restoreIntoFreshCluster := func(archivePath string) *postgres.DB {
		t.Helper()
		fx.stopPG()
		closeRuntimeStores()
		if err := os.RemoveAll(fx.paths.PGData); err != nil {
			t.Fatal(err)
		}
		if res, err := storeInit(opsEnv, fx.flags, false); err != nil || res.InstallationID != initRes.InstallationID {
			t.Fatalf("re-init: %+v %v", res, err)
		}
		fx.startPG(t)
		adm := c.admin(t)
		if err := adm.BootstrapRoles(ctx); err != nil {
			t.Fatalf("bootstrap roles: %v", err)
		}
		if _, err := adm.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
			t.Fatal(err)
		}
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if out, err := runPGCmd(rctx, nil, fx.bins.PGRestore, "-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.flags.port),
			"-U", c.osUser, "-d", fx.paths.Database, "--exit-on-error", "--single-transaction", archivePath); err != nil {
			t.Fatalf("pg_restore: %v\n%s", err, out)
		}
		var b postgres.Barrier
		if err := c.runJSON(t, &b, "fence", "--reason", "fenced restore target"); err != nil {
			t.Fatalf("fence restored target: %v", err)
		}
		return adm
	}

	// 1. Exact-frontier restore: verifyStoreReopenEvidence resolves [store]
	// authority_witness_dir from config.toml and agrees on custom history_lineage.
	admExact := restoreIntoFreshCluster(exactDump.Archive)
	var vres storeWitnessVerifyResult
	verr := witnessEnv.runWitnessJSON(t, &vres, "verify", "--by", "alice")
	if independent {
		if verr != nil || !vres.OK || vres.Mode != "fenced_maintenance_readonly" || vres.WritersAllowed || !vres.AuthorityVerified || vres.HistoryLineage != customLineage {
			t.Fatalf("fenced witness verify on exact-frontier custom-lineage restore = (%+v, %v)", vres, verr)
		}
	}
	var reopenRep postgres.VerifyReport
	_ = c.runJSON(t, &reopenRep, "verify")
	if independent {
		joined := strings.Join(reopenRep.Failures, "; ")
		if strings.Contains(joined, "authority witness") {
			t.Fatalf("exact-frontier custom-lineage restore must pass authority witness check via [store] authority_witness_dir; failures=%q", joined)
		}
	}
	admExact.Close()

	// 2. Older dump behind the witness: both fenced witness verify and reopen
	// verify must refuse and keep writers fenced without opening any writer.
	admBehind := restoreIntoFreshCluster(olderDump.Archive)
	if err := witnessEnv.runWitnessJSON(t, &vres, "verify", "--by", "alice"); err == nil || vres.OK {
		t.Fatalf("fenced witness verify must refuse restore behind witness: %+v", vres)
	}
	if independent && (vres.Mode != "fenced_maintenance_readonly" || vres.WritersAllowed || string(vres.Continuity.Status) != "behind" || vres.Continuity.StorageCommitPos != 2 || vres.Continuity.WitnessFrontierPos != 3) {
		t.Fatalf("fenced witness verify behind report = %+v, want fenced_maintenance_readonly/behind storage=2 witness=3", vres)
	}
	if err := c.runJSON(t, &reopenRep, "verify"); err == nil || reopenRep.OK {
		t.Fatalf("reopen verify must refuse restore behind witness: %+v", reopenRep)
	}
	if !strings.Contains(strings.Join(reopenRep.Failures, "; "), "authority commit 2") {
		t.Fatalf("expected authority commit mismatch on behind restore, got %v", reopenRep.Failures)
	}
	var writerSessions int
	if err := admBehind.Pool().QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename IN ('qm_app', 'qm_worker', 'qm_authority')`).Scan(&writerSessions); err != nil {
		t.Fatalf("query writer sessions: %v", err)
	}
	if writerSessions != 0 {
		t.Fatalf("fenced maintenance verify opened %d writer sessions, want 0", writerSessions)
	}
	admBehind.Close()
}
