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
	for _, want := range []string{"store reopen status", "record-frontier", "replay-witness", "release [options] --barrier ID", "--witness-dir DIR"} {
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
	if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"reopen", "replay-witness", "--witness-dir", "relative/dir"}); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
		t.Fatalf("relative --witness-dir: %v", err)
	}
	for _, role := range []string{postgres.RoleApp, postgres.RoleWorker, postgres.RoleAuthority} {
		err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"reopen", "status", "--user", role})
		if !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "refuses writer role") {
			t.Fatalf("--user %s: err = %v, want store.ErrInvalidInput refusing writer role", role, err)
		}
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

func TestStoreReopenArchiveWaitScaling(t *testing.T) {
	cases := []struct {
		name           string
		archiveTimeout int
		wantWait       time.Duration
	}{
		{name: "default when unset", archiveTimeout: 0, wantWait: storeWALDefaultArchiveTimeout + storeReopenArchiveWaitGrace},
		{name: "default when negative", archiveTimeout: -5, wantWait: storeWALDefaultArchiveTimeout + storeReopenArchiveWaitGrace},
		{name: "short 1s timeout", archiveTimeout: 1, wantWait: time.Second + storeReopenArchiveWaitGrace},
		{name: "explicit 60s timeout", archiveTimeout: 60, wantWait: 60*time.Second + storeReopenArchiveWaitGrace},
		{name: "above 60s timeout", archiveTimeout: 180, wantWait: 180*time.Second + storeReopenArchiveWaitGrace},
		{name: "max 1h timeout", archiveTimeout: 3600, wantWait: storeWALMaxArchiveTimeout + storeReopenArchiveWaitGrace},
		{name: "above max clamped to 1h", archiveTimeout: 7200, wantWait: storeWALMaxArchiveTimeout + storeReopenArchiveWaitGrace},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			paths := storePaths{
				PGData:            "/var/lib/qm/pg18",
				DataDir:           "/var/lib/qm",
				ConfigDir:         "/etc/qm/pg",
				BackupDir:         "/mnt/backup/qm",
				SocketDir:         "/run/qm-pg",
				Database:          storeDefaultDatabase,
				Port:              storeDefaultPort,
				ArchiveTimeoutSec: tc.archiveTimeout,
			}
			gotWait := storeReopenArchiveWait(paths)
			if gotWait != tc.wantWait {
				t.Fatalf("storeReopenArchiveWait(%ds) = %s, want %s", tc.archiveTimeout, gotWait, tc.wantWait)
			}
			if gotIdle := storeReopenTxIdleTimeout(paths); gotIdle <= gotWait {
				t.Fatalf("storeReopenTxIdleTimeout(%ds) = %s, want > %s", tc.archiveTimeout, gotIdle, gotWait)
			}

			args := storeReopenCaptureArchiveArgs(paths, "0/3009370")
			waitIdx := slices.Index(args, "--wait")
			if waitIdx < 0 || waitIdx+1 >= len(args) {
				t.Fatalf("capture archive args missing --wait: %v", args)
			}
			parsedWait, err := time.ParseDuration(args[waitIdx+1])
			if err != nil {
				t.Fatalf("parse --wait %q: %v", args[waitIdx+1], err)
			}
			if parsedWait != tc.wantWait {
				t.Fatalf("--wait = %s (%q), want %s", parsedWait, args[waitIdx+1], tc.wantWait)
			}
			ackIdx := slices.Index(args, "--ack-lsn")
			if ackIdx < 0 || ackIdx+1 >= len(args) || args[ackIdx+1] != "0/3009370" {
				t.Fatalf("capture archive args missing pinned --ack-lsn: %v", args)
			}
			if slices.Contains(args, "--switch") || slices.Contains(args, "--allow-same-device") || slices.Contains(args, "--archive-dir") {
				t.Fatalf("capture archive args must not force switch, override failure domain, or accept alternate archive dir: %v", args)
			}
			if !slices.Contains(args, "--json") {
				t.Fatalf("capture archive args missing --json: %v", args)
			}
		})
	}

	// Verify cluster.json archive_timeout_s > 60s flows through path resolution
	// into the scaled --wait argument.
	root := t.TempDir()
	cfgDir := filepath.Join(root, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := storeClusterMeta{
		Version:        1,
		InstallationID: "qm-wait-test",
		WALArchive: &storeWALArchiveConfig{
			ArchiveDir:        filepath.Join(root, "wal"),
			BackupDir:         filepath.Join(root, "bk"),
			Helper:            "/opt/qm/quartermaster",
			ArchiveTimeoutSec: 3600,
		},
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePaths{ConfigDir: cfgDir}.ClusterMetaPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveStorePathsOn(defaultPlatform, storePathFlags{
		dataDir:   filepath.Join(root, "data"),
		configDir: cfgDir,
		socketDir: filepath.Join(root, "sock"),
	}, storeMinPGMajor)
	if err != nil {
		t.Fatalf("resolveStorePathsOn: %v", err)
	}
	if got := storeReopenArchiveWait(resolved); got != storeWALMaxArchiveTimeout+storeReopenArchiveWaitGrace {
		t.Fatalf("resolved archive wait = %s, want %s", got, storeWALMaxArchiveTimeout+storeReopenArchiveWaitGrace)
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

// TestStoreReopenCLIReplayWitnessEndToEnd exercises `quartermaster store reopen
// replay-witness` against a real logical dump restore into a fresh PostgreSQL
// cluster (new system_identifier and anchor_oid) behind an independent witness:
//   - Before replay: both `store witness verify` and `store reopen verify` refuse.
//   - `store reopen replay-witness` replays the witnessed close inside the reopen
//     maintenance transaction with 0 writer sessions, leaving the authority
//     STOPPED with continuity_proved=true.
//   - `store witness verify` (fenced read-only) recognizes proved continuity,
//     `store reopen verify` passes both table parity and authority witness checks,
//     and `release` reopens writers while keeping authority STOPPED until
//     explicit `store witness release`.
//   - An unreplayable logical restore (missing task row) refuses in
//     `store reopen replay-witness` and keeps verify refused.
func TestStoreReopenCLIReplayWitnessEndToEnd(t *testing.T) {
	clearWitnessOperatorEnv(t)
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	const customLineage = "lin-reopen-replay-cli"
	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	// Put the witness and store config dir (reopen-journal.jsonl) on an
	// independent device from PGDATA so both witness and journal independence
	// checks pass with zero overrides.
	if err := os.MkdirAll(fx.paths.PGData, 0o700); err != nil {
		t.Fatal(err)
	}
	witnessEnv := &authorityWitnessTestEnv{fx: fx, witnessDir: filepath.Join(fx.root, "wit")}
	if !witnessEnv.useIndependentWitnessDir(t) {
		t.Skip("second fixture filesystem unavailable for strict independent witness qualification")
	}
	if err := os.RemoveAll(fx.paths.PGData); err != nil {
		t.Fatal(err)
	}
	prevAllowSame := authorityWitnessAllowSameDevice
	authorityWitnessAllowSameDevice = false
	t.Cleanup(func() { authorityWitnessAllowSameDevice = prevAllowSame })

	indepConfigDir := filepath.Join(filepath.Dir(witnessEnv.witnessDir), "store-cfg")
	fx.flags.configDir = indepConfigDir
	fx.paths.ConfigDir = indepConfigDir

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

	var wInit storeWitnessInitResult
	if err := witnessEnv.runWitnessJSON(t, &wInit, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err != nil {
		t.Fatalf("store witness init: %v", err)
	}

	t1 := witnessEnv.create(t, "closed before dump")
	t2 := witnessEnv.create(t, "closed after dump via authority")
	t3 := witnessEnv.create(t, "closed after witness release")
	if err := witnessEnv.runtime(t).closeTaskAsAuthority(ctx, t1, "before dump", "alice", true); err != nil {
		t.Fatalf("closeTaskAsAuthority %s: %v", t1, err)
	}
	dumpBehind, err := storeBackup(opsEnv, fx.flags, "behind-t2", c.osUser, false)
	if err != nil {
		t.Fatalf("backup behind t2: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	if err := witnessEnv.runtime(t).closeTaskAsAuthority(ctx, t2, "after dump", "alice", true); err != nil {
		t.Fatalf("closeTaskAsAuthority %s: %v", t2, err)
	}

	var srcBarrier postgres.Barrier
	if err := c.runJSON(t, &srcBarrier, "fence", "--reason", "source frontier"); err != nil {
		t.Fatalf("source fence: %v", err)
	}
	closeRuntimeStores()
	var fr storeReopenFrontierResult
	if err := c.runJSON(t, &fr, "record-frontier"); err != nil {
		t.Fatalf("record-frontier: %v", err)
	}
	if fr.Frontier.AuthorityCommitPos != 3 {
		t.Fatalf("recorded frontier authority_commit_pos = %d, want 3", fr.Frontier.AuthorityCommitPos)
	}

	restoreIntoFreshCluster := func(archivePath string) (*postgres.DB, postgres.Barrier) {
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
		return adm, b
	}
	assertNoWriters := func(adm *postgres.DB) {
		t.Helper()
		var n int
		if err := adm.Pool().QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename IN ('qm_app', 'qm_worker', 'qm_authority')`).Scan(&n); err != nil {
			t.Fatalf("query writer sessions: %v", err)
		}
		if n != 0 {
			t.Fatalf("expected 0 writer sessions, found %d", n)
		}
	}

	// Restore logical dump behind witness into a fresh cluster.
	adm, dstBarrier := restoreIntoFreshCluster(dumpBehind.Archive)

	// Before replay: reopen verify and fenced witness verify both refuse.
	var reopenRep postgres.VerifyReport
	if err := c.runJSON(t, &reopenRep, "verify"); err == nil || reopenRep.OK {
		t.Fatalf("reopen verify before replay must refuse: %+v", reopenRep)
	}
	var wv storeWitnessVerifyResult
	if err := witnessEnv.runWitnessJSON(t, &wv, "verify", "--by", "alice"); err == nil || wv.OK {
		t.Fatalf("fenced witness verify before replay must refuse: %+v", wv)
	}

	// Replay witnessed authority commits via CLI on the maintenance path.
	var replayRep postgres.AuthorityReplayReport
	if err := c.runJSON(t, &replayRep, "replay-witness"); err != nil {
		t.Fatalf("store reopen replay-witness: %v (%+v)", err, replayRep)
	}
	if !replayRep.OK || replayRep.FromCommitPos != 2 || replayRep.ToCommitPos != 3 || replayRep.ReplayedCommits != 1 ||
		replayRep.Barrier != "stopped" || !replayRep.ContinuityProved || replayRep.FenceTermFloor != 1 {
		t.Fatalf("unexpected CLI replay report: %+v", replayRep)
	}
	assertNoWriters(adm)

	// Fenced witness status & verify now report proved continuity in STOPPED.
	var wst storeWitnessStatusResult
	if err := witnessEnv.runWitnessJSON(t, &wst, "status"); err != nil {
		t.Fatalf("fenced witness status after replay: %v", err)
	}
	if wst.WritersAllowed || wst.Verified || !wst.Continuity.StorageContinuityProved || wst.Continuity.StorageCommitPos != 3 || wst.Continuity.WitnessFrontierPos != 3 {
		t.Fatalf("unexpected fenced witness status after replay: %+v", wst)
	}
	if err := witnessEnv.runWitnessJSON(t, &wv, "verify", "--by", "alice"); err != nil {
		t.Fatalf("fenced witness verify after replay: %v (%+v)", err, wv)
	}
	if !wv.OK || wv.Mode != "fenced_maintenance_readonly" || !wv.ContinuityProved || wv.AuthorityVerified || wv.WritersAllowed {
		t.Fatalf("unexpected fenced witness verify after replay: %+v", wv)
	}
	// Early VerifyProvedAuthorityFrontier failure (missing witness dir) must
	// still preserve the persisted STOPPED barrier in the error report.
	var wvMissing storeWitnessVerifyResult
	missingWitnessDir := filepath.Join(filepath.Dir(witnessEnv.witnessDir), "missing-witness-dir")
	if err := witnessEnv.runWitnessJSON(t, &wvMissing, "verify", "--by", "alice", "--witness-dir", missingWitnessDir); err == nil {
		t.Fatalf("fenced witness verify with missing dir unexpectedly succeeded: %+v", wvMissing)
	}
	if wvMissing.Mode != "fenced_maintenance_readonly" || wvMissing.Barrier != "stopped" {
		t.Fatalf("missing-dir fenced witness verify must preserve STOPPED barrier: %+v", wvMissing)
	}
	assertNoWriters(adm)

	// CLI reopen verify runs real verifyStoreReopenEvidence: authority witness
	// and all table digests must now pass (only WAL archive coverage is absent
	// because this fixture did not configure `store wal`).
	var reopenRepAfter postgres.VerifyReport
	_ = c.runJSON(t, &reopenRepAfter, "verify")
	if len(reopenRepAfter.Tables) != 0 {
		t.Fatalf("reopen verify after replay reported table mismatches: %+v (failures=%v)", reopenRepAfter.Tables, reopenRepAfter.Failures)
	}
	if strings.Contains(strings.Join(reopenRepAfter.Failures, "; "), "authority witness") {
		t.Fatalf("reopen verify after replay still failed authority witness check: %v", reopenRepAfter.Failures)
	}

	// Complete verify + release through Reopener with real VerifyAuthorityFrontierForReopen
	// and registered restore hooks (event_cursor_refusal + restore_floors).
	journal, err := postgres.OpenReopenJournal(filepath.Join(fx.flags.configDir, storeReopenJournalName), fx.paths.PGData)
	if err != nil {
		t.Fatal(err)
	}
	r, err := postgres.NewReopener(adm, postgres.ReopenOptions{
		Journal:     journal,
		Hooks:       registeredStoreReopenHooks(),
		TapTokenTTL: tapTTL,
		VerifyEvidence: func(ctx context.Context, tx pgx.Tx, in postgres.RestoreHookInput) error {
			var pgdata string
			if err := tx.QueryRow(ctx, `SELECT current_setting('data_directory')`).Scan(&pgdata); err != nil {
				return err
			}
			if err := journal.CheckIndependent(pgdata); err != nil {
				return err
			}
			_, err := postgres.VerifyAuthorityFrontierForReopen(ctx, tx, witnessEnv.witnessDir, in.Frontier)
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if vrep, err := r.Verify(ctx); err != nil || !vrep.OK {
		t.Fatalf("Reopener.Verify after CLI replay = (%+v, %v)", vrep, err)
	}
	if _, err := r.Release(ctx, dstBarrier.ID); err != nil {
		t.Fatalf("Reopener.Release after CLI replay: %v", err)
	}
	adm.Close()

	// Writers are back, but authority writes MUST stay STOPPED until explicit
	// `store witness release`.
	closeRuntimeStores()
	if err := witnessEnv.close(t3); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("close after reopen release before witness release err = %v, want errAuthorityStopped", err)
	}
	var wrel storeWitnessReleaseResult
	if err := witnessEnv.runWitnessJSON(t, &wrel, "release", "--confirm-isolation", "--confirm-clock-config", "--confirm-indeterminate-owned", "--by", "alice"); err != nil {
		t.Fatalf("store witness release: %v", err)
	}
	if wrel.FenceTerm != 2 || wrel.Barrier != "active" {
		t.Fatalf("unexpected witness release result: %+v", wrel)
	}
	if err := witnessEnv.close(t3); err != nil {
		t.Fatalf("close %s after witness release: %v", t3, err)
	}

	// Unreplayable logical restore via CLI: create and close a new task after
	// taking a dump, restore the dump (missing the task row), and verify that
	// `store reopen replay-witness` refuses cleanly and keeps verify refused.
	dumpBeforeLost, err := storeBackup(opsEnv, fx.flags, "before-lost-task", c.osUser, false)
	if err != nil {
		t.Fatalf("backup before lost task: %v", err)
	}
	tLost := witnessEnv.create(t, "created and closed after dump")
	if err := witnessEnv.runtime(t).closeTaskAsAuthority(ctx, tLost, "lost after dump", "alice", true); err != nil {
		t.Fatalf("closeTaskAsAuthority %s: %v", tLost, err)
	}
	admLost, _ := restoreIntoFreshCluster(dumpBeforeLost.Archive)
	var lostReplay postgres.AuthorityReplayReport
	if err := c.runJSON(t, &lostReplay, "replay-witness"); err == nil || lostReplay.OK || lostReplay.Reason != "redo_replay_rejected_by_storage" {
		t.Fatalf("unreplayable CLI replay-witness = (%+v, %v), want refused/redo_replay_rejected_by_storage", lostReplay, err)
	}
	assertNoWriters(admLost)
	var reopenRepLost postgres.VerifyReport
	if err := c.runJSON(t, &reopenRepLost, "verify"); err == nil || reopenRepLost.OK {
		t.Fatalf("reopen verify after unreplayable replay must refuse: %+v", reopenRepLost)
	}
	admLost.Close()
}
