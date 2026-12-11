package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// authorityWitnessTestEnv points the production runtime at an isolated
// ephemeral store fixture and an isolated witness directory. The witness
// starts in the fixture's private temp root (same device as PGDATA), so the
// test-only same-device override is enabled and the continuity report must
// show it. useIndependentWitnessDir may move it to a private directory on
// another device (/dev/shm or /var/tmp, removed on cleanup), because the
// fixture root and TMPDIR always share PGDATA's device.
type authorityWitnessTestEnv struct {
	fx         *ephemeralPGFixture
	cfg        Config
	witnessDir string
}

func newAuthorityWitnessTestEnv(t *testing.T) *authorityWitnessTestEnv {
	t.Helper()
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)
	fx := newEphemeralStoreFixture(t)
	initRes, err := storeInit(storeOpsEnv{Stdout: io.Discard, Stderr: io.Discard}, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-witness-fixture"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qcfg")
	repoDir := filepath.Join(fx.root, "repo")
	for _, d := range []string{cfgDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	body := fmt.Sprintf(`repo = %q
operator = "alice"

[repos]
app = %q

[repo_prefixes]
app = "wt"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, repoDir, repoDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir,
		fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if !cfg.isPostgresStore(os.Getenv) {
		t.Fatal("fixture config did not select the postgres store")
	}
	witnessDir := filepath.Join(fx.root, "wit")
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], witnessDir)
	prev := authorityWitnessAllowSameDevice
	authorityWitnessAllowSameDevice = true
	t.Cleanup(func() { authorityWitnessAllowSameDevice = prev })
	return &authorityWitnessTestEnv{fx: fx, cfg: cfg, witnessDir: witnessDir}
}

func (e *authorityWitnessTestEnv) runtime(t *testing.T) *pgRuntime {
	t.Helper()
	rt, ok, err := openRuntimePG(context.Background())
	if err != nil || !ok {
		t.Fatalf("openRuntimePG = (%v, %v)", ok, err)
	}
	return rt
}

func (e *authorityWitnessTestEnv) create(t *testing.T, title string) string {
	t.Helper()
	b, err := Beads{}.Create(BeadCreateOpts{Title: title, Type: "task", Labels: []string{"repo:app"}})
	if err != nil {
		t.Fatalf("Create %q: %v", title, err)
	}
	return b.ID
}

// close runs the production CLI close path (gates, notes, sealed authority
// close) as the configured operator.
func (e *authorityWitnessTestEnv) close(id string) error {
	return closeBead(e.cfg, liveCloseEnv(e.cfg), id, "fixture close of "+id, "alice", io.Discard)
}

// restart simulates a new process: every pooled runtime and its cached
// authority engine are dropped.
func (e *authorityWitnessTestEnv) restart() { closeRuntimeStores() }

func (e *authorityWitnessTestEnv) sql(t *testing.T, q string) string {
	t.Helper()
	return strings.TrimSpace(e.fx.execSQL(t, "\\set QUIET on\n\\pset format unaligned\n\\pset tuples_only on\n"+q))
}

// snapshotPGData takes a cold file-level copy of PGDATA (a filesystem backup).
func (e *authorityWitnessTestEnv) snapshotPGData(t *testing.T, name string) string {
	t.Helper()
	e.restart()
	e.fx.stopPG()
	dst := filepath.Join(e.fx.root, name)
	copyTreeForTest(t, e.fx.paths.PGData, dst)
	e.fx.startPG(t)
	return dst
}

// restorePGData replaces PGDATA with an older cold copy, as a media restore
// would; the witness directory is untouched.
func (e *authorityWitnessTestEnv) restorePGData(t *testing.T, from, keepAs string) {
	t.Helper()
	e.restart()
	e.fx.stopPG()
	if err := os.Rename(e.fx.paths.PGData, filepath.Join(e.fx.root, keepAs)); err != nil {
		t.Fatal(err)
	}
	copyTreeForTest(t, from, e.fx.paths.PGData)
	e.fx.startPG(t)
}

func copyTreeForTest(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(target, raw, info.Mode().Perm())
		}
	})
	if err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}

// writerFenced reports a writer refused by the restore barrier: by the
// driver gate, or by the server's zero connection limit once fenced.
func writerFenced(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, postgres.ErrRestoreBarrier) || (errors.As(err, &pgErr) && pgErr.Code == "53300")
}

// useIndependentWitnessDir moves the witness (before enrollment) to a
// directory on a device other than PGDATA's when the host has one, and
// reports whether it did.
func (e *authorityWitnessTestEnv) useIndependentWitnessDir(t *testing.T) bool {
	t.Helper()
	var data syscall.Stat_t
	if err := syscall.Stat(e.fx.paths.PGData, &data); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"/dev/shm", "/var/tmp"} {
		var st syscall.Stat_t
		if err := syscall.Stat(base, &st); err != nil || st.Dev == data.Dev {
			continue
		}
		d, err := os.MkdirTemp(base, "qmw")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		e.witnessDir = filepath.Join(d, "w")
		t.Setenv(envNames(authorityWitnessDirSuffix)[0], e.witnessDir)
		return true
	}
	return false
}

func (e *authorityWitnessTestEnv) status(t *testing.T) authorityContinuityReport {
	t.Helper()
	rep, err := e.runtime(t).authorityContinuityStatus(context.Background())
	if err != nil {
		t.Fatalf("authorityContinuityStatus: %v", err)
	}
	return rep
}

func (e *authorityWitnessTestEnv) release(t *testing.T) error {
	t.Helper()
	return e.runtime(t).releaseAuthorityBarrier(context.Background(), waitauthority.ReleaseRequest{
		IsolationConfirmed:             true,
		ValidClockAndConfig:            true,
		IndeterminateDispositionsOwned: true,
		OperatorPrincipal:              "alice",
	})
}

// TestStoreAuthorityWitnessRestoreHoldsStoppedUntilRelease drives the
// production close path and startup gate against a real ephemeral PostgreSQL
// cluster. A logical restore behind the witness changes the cluster
// incarnation, so the restore barrier fences every writer and refuses to
// reopen while the witness shows the authority behind. A cold PGDATA copy
// keeps the incarnation, so only the witness catches it: the runtime holds
// STOPPED and cannot be released when the lost interval is not replayable.
func TestStoreAuthorityWitnessRestoreHoldsStoppedUntilRelease(t *testing.T) {
	env := newAuthorityWitnessTestEnv(t)
	ctx := context.Background()
	t1 := env.create(t, "first sealed close")
	t2 := env.create(t, "close lost by restore and replayed")
	t3 := env.create(t, "close attempted while fenced")
	// The maintenance-path witness check only classifies a witness on a
	// device independent of PGDATA; use one when the host has it.
	independent := env.useIndependentWitnessDir(t)
	t.Logf("witness on a device independent of PGDATA: %v", independent)

	// Not enrolled: the Postgres close path fails closed.
	if err := env.close(t1); !errors.Is(err, errAuthorityNotEnrolled) {
		t.Fatalf("close before enrollment err = %v, want errAuthorityNotEnrolled", err)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t1+"';"); got != "open" {
		t.Fatalf("%s status after refused close = %q", t1, got)
	}

	witID, err := env.runtime(t).enrollAuthorityWitness(ctx, env.witnessDir, "alice")
	if err != nil {
		t.Fatalf("enrollAuthorityWitness: %v", err)
	}
	if _, err := env.runtime(t).enrollAuthorityWitness(ctx, env.witnessDir, "alice"); err == nil {
		t.Fatal("second enrollment accepted")
	}

	if err := env.close(t1); err != nil {
		t.Fatalf("sealed close %s: %v", t1, err)
	}
	if got := env.sql(t, "SELECT commit_pos || '/' || fence_term || '/' || close_mode || '/' || (proof_json->>'authority_path') FROM qm_auth.close_proofs WHERE task_id = '"+t1+"';"); got != "2/1/direct_local_operator/direct_close_v1" {
		t.Fatalf("%s close proof = %q, want sealed at commit 2 fence 1", t1, got)
	}
	rep := env.status(t)
	if !rep.Continuity.Verified() || rep.WitnessID != witID || rep.EnrolledID != witID || rep.Continuity.WitnessFrontierPos != 2 {
		t.Fatalf("status after first close = %+v", rep)
	}
	switch {
	case independent && (rep.Independence == nil || rep.Independence.SameDeviceOverride || !rep.Verified()):
		t.Fatalf("witness on a separate device must qualify: %+v", rep.Independence)
	case !independent && (rep.Independence == nil || !rep.Independence.SameDeviceOverride || rep.Verified()):
		t.Fatalf("same-device fixture witness must not qualify: %+v", rep.Independence)
	}

	// Scenario A: restore loses a sealed close whose redo the witness holds.
	backupA := filepath.Join(env.fx.root, "checkpoint.dump")
	p := env.fx.paths
	port := fmt.Sprint(p.Port)
	if out, err := runPGCmd(ctx, nil, env.fx.bins.PGDump, "-h", p.SocketDir, "-p", port, "-d", p.Database, "-Fc", "-f", backupA); err != nil {
		t.Fatalf("dump fixture: %v: %s", err, out)
	}
	if err := env.close(t2); err != nil {
		t.Fatalf("sealed close %s: %v", t2, err)
	}
	// Keep the newer database untouched under another name. Restore the
	// dump into a fresh database on the fixture socket, including its marker.
	env.restart()
	if out, err := runPGCmd(ctx, nil, env.fx.bins.PSQL, "-X", "-h", p.SocketDir, "-p", port, "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", "ALTER DATABASE "+pgSQLIdent(p.Database)+" RENAME TO retained_newer"); err != nil {
		t.Fatalf("retain newer fixture database: %v: %s", err, out)
	}
	if out, err := runPGCmd(ctx, nil, env.fx.bins.PGRestore, "--exit-on-error", "--create", "-h", p.SocketDir, "-p", port, "-d", "postgres", backupA); err != nil {
		t.Fatalf("restore checkpoint into fresh fixture database: %v: %s", err, out)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t2+"';"); got != "open" {
		t.Fatalf("restored %s status = %q, want open (older PGDATA)", t2, got)
	}
	// The logical restore recreated the store tables, so the cluster
	// incarnation changed: the restore barrier fences every writer role,
	// qm_authority included, before the authority startup gate can run.
	if err := env.close(t3); !errors.Is(err, postgres.ErrRestoreBarrier) {
		t.Fatalf("close after logical restore err = %v, want ErrRestoreBarrier", err)
	}
	// On the maintenance path the witness shows the restored authority is
	// behind; the barrier refuses verification and release.
	maint, err := postgres.Open(ctx, postgres.Config{SocketDir: p.SocketDir, Port: p.Port, Database: p.Database, ExpectedPGData: p.PGData, RequireIdentityTable: true, MaxConns: 2})
	if err != nil {
		t.Fatalf("open maintenance db: %v", err)
	}
	tx, err := maint.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	cont, cerr := postgres.VerifyAuthorityFrontier(ctx, tx, env.witnessDir)
	_ = tx.Rollback(ctx)
	maint.Close()
	if cerr == nil || cont.Verified() {
		t.Fatalf("VerifyAuthorityFrontier on the restored store = %+v, %v; want refused", cont, cerr)
	}
	if independent && (cont.Status != waitauthority.ContinuityBehind || cont.StorageCommitPos != 2 || cont.WitnessFrontierPos != 3) {
		t.Fatalf("restored authority must be behind the witness (storage 2, witness 3): %+v", cont)
	}
	cli := &reopenCLIFixture{fx: env.fx, flags: []string{
		"--data-dir", env.fx.flags.dataDir, "--config-dir", env.fx.flags.configDir, "--backup-dir", env.fx.flags.backupDir,
		"--socket-dir", env.fx.flags.socketDir, "--database", env.fx.flags.database, "--port", port,
	}}
	var barrier postgres.Barrier
	if err := cli.runJSON(t, &barrier, "fence", "--reason", "restored behind the witness"); err != nil {
		t.Fatalf("fence restored store: %v", err)
	}
	var vrep postgres.VerifyReport
	if err := cli.runJSON(t, &vrep, "verify"); err == nil || vrep.OK {
		t.Fatalf("verify accepted a restore behind the witness: %+v", vrep)
	}
	if err := cli.runJSON(t, nil, "release", "--barrier", barrier.ID); err == nil {
		t.Fatal("release accepted a restore behind the witness")
	}
	// Fenced, the server itself now refuses writer logins (connection
	// limit 0) before the driver gate runs.
	env.restart()
	if err := env.close(t3); !writerFenced(err) {
		t.Fatalf("close after refused reopen err = %v, want a fenced writer", err)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t3+"';"); got != "open" {
		t.Fatalf("%s closed while fenced: %q", t3, got)
	}
	// Discard the fenced restore and resume on the retained original, which
	// never changed incarnation and still matches the witness.
	env.restart()
	for _, stmt := range []string{
		"DROP DATABASE " + pgSQLIdent(p.Database) + " WITH (FORCE)",
		"ALTER DATABASE retained_newer RENAME TO " + pgSQLIdent(p.Database),
	} {
		if out, err := runPGCmd(ctx, nil, env.fx.bins.PSQL, "-X", "-h", p.SocketDir, "-p", port, "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", stmt); err != nil {
			t.Fatalf("%s: %v: %s", stmt, err, out)
		}
	}
	if err := env.close(t3); err != nil {
		t.Fatalf("close on the retained original: %v", err)
	}
	if got := env.sql(t, "SELECT commit_pos || '/' || fence_term FROM qm_auth.close_proofs WHERE task_id = '"+t3+"';"); got != "4/1" {
		t.Fatalf("%s proof on the retained original = %q, want commit 4 under fence 1", t3, got)
	}

	// Scenario A2: a cold PGDATA copy keeps the incarnation, so the restore
	// barrier does not fence it; the authority startup gate replays the
	// witnessed close it lost, holds STOPPED across restarts, and only an
	// explicit release lets authority writes resume under a new fence term.
	t6 := env.create(t, "close lost by a cold-copy restore and replayed")
	t7 := env.create(t, "close attempted while stopped")
	const bindingSQL = "SELECT b.system_identifier || '/' || b.timeline_id || '/' || b.anchor_oid || '/' || (l.system_identifier = b.system_identifier AND l.timeline_id = b.timeline_id AND l.anchor_oid = b.anchor_oid) FROM qm_core.store_incarnation b, qm_core.live_store_incarnation() l;"
	bindingBefore := env.sql(t, bindingSQL)
	if !strings.HasSuffix(bindingBefore, "/true") {
		t.Fatalf("store not bound to the live incarnation before the cold copy: %q", bindingBefore)
	}
	backupA2 := env.snapshotPGData(t, "pgdata-a2")
	if err := env.close(t6); err != nil {
		t.Fatalf("sealed close %s: %v", t6, err)
	}
	env.restorePGData(t, backupA2, "pgdata-before-a2")
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t6+"';"); got != "open" {
		t.Fatalf("restored %s status = %q, want open (older PGDATA)", t6, got)
	}
	// The premise: the cold copy kept the incarnation, so the barrier is not
	// involved and only the witness catches the lost close.
	if got := env.sql(t, bindingSQL); got != bindingBefore {
		t.Fatalf("cold copy changed the incarnation binding: %q, was %q", got, bindingBefore)
	}
	if got := env.sql(t, "SELECT count(*) FROM qm_core.restore_barriers;"); got != "0" {
		t.Fatalf("cold copy opened %s restore barrier(s)", got)
	}
	if err := env.close(t7); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("close after cold-copy restore err = %v, want errAuthorityStopped", err)
	}
	if got := env.sql(t, "SELECT barrier_state || '/' || continuity_proved || '/' || commit_pos FROM qm_auth.installations;"); got != "stopped/true/5" {
		t.Fatalf("installation after startup gate = %q, want stopped/true/5", got)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t6+"';"); got != "closed" {
		t.Fatalf("%s after witness replay = %q, want closed", t6, got)
	}
	for range 2 {
		env.restart()
		if err := env.close(t7); !errors.Is(err, errAuthorityStopped) {
			t.Fatalf("close while STOPPED err = %v, want errAuthorityStopped", err)
		}
		rep := env.status(t)
		if rep.Continuity.Status != waitauthority.ContinuityStopped || !rep.Continuity.StorageContinuityProved ||
			rep.Continuity.StorageCommitPos != 5 || rep.Continuity.WitnessFrontierPos != 5 {
			t.Fatalf("status while STOPPED = %+v, want storage and witness both at 5", rep.Continuity)
		}
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t7+"';"); got != "open" {
		t.Fatalf("%s closed while STOPPED: %q", t7, got)
	}
	if err := env.release(t); err != nil {
		t.Fatalf("explicit release: %v", err)
	}
	if err := env.close(t7); err != nil {
		t.Fatalf("close after release: %v", err)
	}
	if got := env.sql(t, "SELECT commit_pos || '/' || fence_term FROM qm_auth.close_proofs WHERE task_id = '"+t7+"';"); got != "7/2" {
		t.Fatalf("%s proof after release = %q, want commit 7 under fence 2", t7, got)
	}

	// Scenario B: the lost interval needs a task row the older PGDATA never
	// had, so the redo cannot be replayed. The runtime stays STOPPED and
	// refuses release.
	backupB := env.snapshotPGData(t, "pgdata-b")
	t4 := env.create(t, "created and closed after the backup")
	if err := env.close(t4); err != nil {
		t.Fatalf("sealed close %s: %v", t4, err)
	}
	env.restorePGData(t, backupB, "pgdata-before-b")
	if got := env.sql(t, "SELECT count(*) FROM qm_core.tasks WHERE id = '"+t4+"';"); got != "0" {
		t.Fatalf("restored PGDATA still has %s (%s)", t4, got)
	}
	t5 := env.create(t, "close attempted after unreplayable restore")
	if err := env.close(t5); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("close after unreplayable restore err = %v, want errAuthorityStopped", err)
	}
	if got := env.sql(t, "SELECT barrier_state || '/' || continuity_proved || '/' || commit_pos || '/' || uncertainty_reason FROM qm_auth.installations;"); got != "stopped/false/7/redo_replay_rejected_by_storage" {
		t.Fatalf("installation after unreplayable restore = %q", got)
	}
	rep = env.status(t)
	if rep.Continuity.Status != waitauthority.ContinuityStopped || rep.Continuity.StorageContinuityProved ||
		rep.Continuity.StorageCommitPos != 7 || rep.Continuity.WitnessFrontierPos != 8 {
		t.Fatalf("status after unreplayable restore = %+v", rep.Continuity)
	}
	if err := env.release(t); err == nil {
		t.Fatal("release accepted without proved continuity")
	}
	if _, err := env.runtime(t).verifyAuthorityContinuity(ctx); err == nil {
		t.Fatal("explicit re-verification proved continuity without the lost task row")
	}
	env.restart()
	if err := env.close(t5); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("close after restart err = %v, want errAuthorityStopped", err)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t5+"';"); got != "open" {
		t.Fatalf("%s closed while STOPPED: %q", t5, got)
	}
}

// TestStoreAuthorityWitnessRefusesMissingCorruptOrUnconfiguredWitness covers
// the fail-closed open paths of the production close.
func TestStoreAuthorityWitnessRefusesMissingCorruptOrUnconfiguredWitness(t *testing.T) {
	env := newAuthorityWitnessTestEnv(t)
	ctx := context.Background()
	t1 := env.create(t, "witness fault target")
	if _, err := env.runtime(t).enrollAuthorityWitness(ctx, env.witnessDir, "alice"); err != nil {
		t.Fatalf("enrollAuthorityWitness: %v", err)
	}
	logPath := filepath.Join(env.witnessDir, "authority-witness.log")
	good, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
	env.restart()
	if err := env.close(t1); !errors.Is(err, errAuthorityWitnessNotConfigured) {
		t.Fatalf("unconfigured witness err = %v", err)
	}
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], env.witnessDir)

	if err := os.WriteFile(logPath, good[:len(good)-3], 0o600); err != nil {
		t.Fatal(err)
	}
	env.restart()
	if err := env.close(t1); !errors.Is(err, errAuthorityStopped) || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("torn witness err = %v, want STOPPED/corrupt", err)
	}
	if err := os.Rename(logPath, logPath+".moved"); err != nil {
		t.Fatal(err)
	}
	env.restart()
	if err := env.close(t1); !errors.Is(err, errAuthorityStopped) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing witness err = %v, want STOPPED/missing", err)
	}
	// A fresh witness cannot be enrolled for an already enrolled installation.
	otherDir := filepath.Join(env.fx.root, "wit2")
	if _, err := env.runtime(t).enrollAuthorityWitness(ctx, otherDir, "alice"); err == nil || !strings.Contains(err.Error(), "re-enrollment is refused") {
		t.Fatalf("re-enrollment with a new witness err = %v", err)
	}
	// An unenrolled witness anchored at the same installation and state (for
	// example a re-created directory) is refused without latching a barrier.
	rt := env.runtime(t)
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	instID, _, err := authorityInstallationID(ctx, authDB)
	if err != nil {
		t.Fatal(err)
	}
	st, err := postgres.NewAuthorityStore(ctx, authDB, instID)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := st.LoadSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitauthority.InitFileWitness(rt.witnessOptions(otherDir), snap, time.Now()); err != nil {
		t.Fatalf("init impostor witness: %v", err)
	}
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], otherDir)
	env.restart()
	if err := env.close(t1); !errors.Is(err, errAuthorityStopped) || !strings.Contains(err.Error(), "witness_identity_mismatch") {
		t.Fatalf("impostor witness err = %v, want STOPPED/witness_identity_mismatch", err)
	}
	if got := env.sql(t, "SELECT barrier_state FROM qm_auth.installations;"); got != "active" {
		t.Fatalf("impostor witness latched the barrier: %q", got)
	}
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], env.witnessDir)

	if err := os.WriteFile(logPath, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath + ".moved"); err != nil {
		t.Fatal(err)
	}
	env.restart()
	var out bytes.Buffer
	if err := closeBead(env.cfg, liveCloseEnv(env.cfg), t1, "close with intact witness", "alice", &out); err != nil {
		t.Fatalf("close with restored intact witness: %v", err)
	}
	if got := env.sql(t, "SELECT barrier_state FROM qm_auth.installations;"); got != "active" {
		t.Fatalf("open-path refusals must not latch a barrier: %q", got)
	}
}
