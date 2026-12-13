package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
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

func clearWitnessOperatorEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"QUARTERMASTER_BEAD",
		"QUARTERMASTER_ROLE",
		"QUARTERMASTER_RPC",
		"QUARTERMASTER_INBOX_RUNNER",
		"QUARTERMASTER_VERIFIER",
		"BD_READONLY",
		layerEnv,
		layerEnvLegacy,
		"BEADS_ACTOR",
	} {
		t.Setenv(k, "")
	}
}

func (e *authorityWitnessTestEnv) storeFlags() []string {
	return []string{
		"--data-dir", e.fx.flags.dataDir,
		"--pgdata", e.fx.paths.PGData,
		"--config-dir", e.fx.flags.configDir,
		"--backup-dir", e.fx.flags.backupDir,
		"--socket-dir", e.fx.flags.socketDir,
		"--database", e.fx.flags.database,
		"--port", strconv.Itoa(e.fx.flags.port),
	}
}

func (e *authorityWitnessTestEnv) writeConfigWithWitnessDir(t *testing.T, witnessDir string) {
	t.Helper()
	cfgDir := filepath.Join(e.fx.root, "qcfg")
	repoDir := filepath.Join(e.fx.root, "repo")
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
`, repoDir, repoDir, e.fx.flags.dataDir, e.fx.paths.PGData, e.fx.flags.configDir, e.fx.flags.backupDir,
		e.fx.flags.socketDir, e.fx.flags.database, e.fx.flags.port)
	if witnessDir != "" {
		body += fmt.Sprintf("authority_witness_dir = %q\n", witnessDir)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	closeRuntimeStores()
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	e.cfg = cfg
}

func (e *authorityWitnessTestEnv) runWitnessJSON(t *testing.T, dst any, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	full := append(append([]string{"witness"}, args...), e.storeFlags()...)
	full = append(full, "--json")
	err := storeCmd(storeOpsEnv{Cfg: e.cfg, Stdout: &out, Stderr: &bytes.Buffer{}}, full)
	var env struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if jerr := json.Unmarshal(out.Bytes(), &env); jerr != nil {
		t.Fatalf("store witness %v --json: bad JSON %q (err=%v)", args, out.String(), err)
	}
	if dst != nil && len(env.Result) > 0 {
		if jerr := json.Unmarshal(env.Result, dst); jerr != nil {
			t.Fatalf("decode store witness %v result: %v (raw=%s)", args, jerr, string(env.Result))
		}
	}
	if err != nil && env.Error != "" {
		return fmt.Errorf("%w: %s", err, env.Error)
	}
	return err
}

// TestStoreWitnessCLILifecycleAndCustody exercises `quartermaster store witness
// init|status|verify|release`, operator-only enforcement, [store]
// authority_witness_dir config loading, custom history_lineage alignment,
// same-device refusal, cold-copy verify+release, and fenced maintenance checks
// that never open normal writers or reset enrollment.
func TestStoreWitnessCLILifecycleAndCustody(t *testing.T) {
	clearWitnessOperatorEnv(t)

	// 1. CLI usage and flag validation.
	t.Run("help and validation", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil || !strings.Contains(out.String(), "store witness init|status|verify|release") {
			t.Fatalf("store help lacks witness: err=%v\n%s", err, out.String())
		}
		out.Reset()
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"witness", "help"}); err != nil {
			t.Fatalf("store witness help: %v", err)
		}
		for _, want := range []string{"--confirm-independent-volume", "--confirm-trusted-custody", "--confirm-isolation", "--confirm-clock-config", "--confirm-indeterminate-owned"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("store witness usage lacks %q:\n%s", want, out.String())
			}
		}
		if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"witness", "bogus"}); err == nil || !strings.Contains(err.Error(), "unknown store witness subcommand") {
			t.Fatalf("unknown witness subcommand err = %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"witness", "init"}); err == nil || !strings.Contains(err.Error(), "--confirm-independent-volume") {
			t.Fatalf("init without confirmations err = %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"witness", "release"}); err == nil || !strings.Contains(err.Error(), "--confirm-isolation") {
			t.Fatalf("release without confirmations err = %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &out}, []string{"witness", "status", "--witness-dir", "relative/dir"}); err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Fatalf("relative --witness-dir err = %v", err)
		}
	})

	// 2. Operator-only enforcement refuses Layer 2, worker/automation env, and
	// non-operator --by before opening any database or witness directory.
	t.Run("operator-only enforcement", func(t *testing.T) {
		cfg := Config{Operator: "alice"}
		for _, sub := range []string{"init", "verify", "release"} {
			for _, tc := range []struct {
				name    string
				env     map[string]string
				by      string
				wantErr error
			}{
				{name: "layer2", env: map[string]string{layerEnv: layerExec}, wantErr: errLayer2Operator},
				{name: "layer2_legacy", env: map[string]string{layerEnvLegacy: layerExec}, wantErr: errLayer2Operator},
				{name: "worker_bead", env: map[string]string{"QUARTERMASTER_BEAD": "task-1"}, wantErr: errNotAutonomous},
				{name: "worker_role", env: map[string]string{"QUARTERMASTER_ROLE": "implementer"}, wantErr: errNotAutonomous},
				{name: "rpc_worker", env: map[string]string{"QUARTERMASTER_RPC": "1"}, wantErr: errNotAutonomous},
				{name: "inbox_runner", env: map[string]string{"QUARTERMASTER_INBOX_RUNNER": "1"}, wantErr: errNotAutonomous},
				{name: "verifier_env", env: map[string]string{"QUARTERMASTER_VERIFIER": "1"}, wantErr: errNotAutonomous},
				{name: "bd_readonly", env: map[string]string{"BD_READONLY": "1"}, wantErr: errNotAutonomous},
				{name: "beads_actor_worker", env: map[string]string{"BEADS_ACTOR": "worker"}, wantErr: errNotAutonomous},
				{name: "by_worker", by: "worker", wantErr: errNotAutonomous},
				{name: "by_coordinator", by: "coordinator", wantErr: errNotAutonomous},
			} {
				p := defaultPlatform
				p.getenv = func(k string) string { return tc.env[k] }
				args := []string{"witness", sub}
				if tc.by != "" {
					args = append(args, "--by", tc.by)
				}
				err := storeCmd(storeOpsEnv{Cfg: cfg, Platform: p, Stdout: io.Discard, Stderr: io.Discard}, args)
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("%s/%s: err = %v, want %v", sub, tc.name, err, tc.wantErr)
				}
			}
		}
	})

	// 3. Full isolated Postgres lifecycle driven via [store] authority_witness_dir
	// in config.toml (with QUARTERMASTER_AUTHORITY_WITNESS_DIR unset).
	env := newAuthorityWitnessTestEnv(t)
	independent := env.useIndependentWitnessDir(t)
	// When a separate device exists, run with the production zero-override path.
	if independent {
		authorityWitnessAllowSameDevice = false
	}
	// Clear the env var and rely strictly on [store] authority_witness_dir.
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
	env.writeConfigWithWitnessDir(t, env.witnessDir)

	// Production same-device refusal: a witness dir inside PGDATA's filesystem
	// must fail closed when authorityWitnessAllowSameDevice is false, leaving
	// qm_auth.installations completely empty (never half-seeding the store).
	if independent {
		sameDevDir := filepath.Join(env.fx.root, "same-dev-wit")
		if err := env.runWitnessJSON(t, nil, "init", "--witness-dir", sameDevDir, "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err == nil || !errors.Is(err, waitauthority.ErrWitnessNotIndependent) {
			t.Fatalf("same-device witness init err = %v, want ErrWitnessNotIndependent", err)
		}
		if got := env.sql(t, "SELECT count(*) FROM qm_auth.installations;"); got != "0" {
			t.Fatalf("refused same-device witness init populated qm_auth.installations (count=%s, want 0)", got)
		}
		preTask := env.create(t, "close check after refused same-device init")
		if err := env.close(preTask); !errors.Is(err, errAuthorityNotEnrolled) {
			t.Fatalf("close after refused init err = %v, want errAuthorityNotEnrolled", err)
		}
	}

	// Status before enrollment is read-only and reports not enrolled.
	var st storeWitnessStatusResult
	if err := env.runWitnessJSON(t, &st, "status"); err != nil {
		t.Fatalf("status before init: %v", err)
	}
	if !st.Configured || st.Enrolled || st.Verified || !st.WritersAllowed || st.HistoryLineage != "lin-witness-fixture" {
		t.Fatalf("unexpected pre-enrollment status: %+v", st)
	}

	// Explicit one-shot enrollment via CLI reads store_identity.history_lineage.
	var initRes storeWitnessInitResult
	if err := env.runWitnessJSON(t, &initRes, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err != nil {
		t.Fatalf("store witness init: %v", err)
	}
	if initRes.WitnessID == "" || initRes.HistoryLineage != "lin-witness-fixture" || initRes.CommitPos != 1 || initRes.FenceTerm != 1 || initRes.Operator != "alice" {
		t.Fatalf("unexpected init result: %+v", initRes)
	}
	if !initRes.Custody.IndependentVolumeAttested || !initRes.Custody.TrustedCustodyAttested || initRes.Custody.WitnessMode != "0700" || initRes.Custody.WitnessUID == nil || *initRes.Custody.WitnessUID != os.Geteuid() {
		t.Fatalf("unexpected custody evidence: %+v", initRes.Custody)
	}
	if got := env.sql(t, "SELECT history_lineage FROM qm_auth.installations;"); got != "lin-witness-fixture" {
		t.Fatalf("qm_auth.installations.history_lineage = %q, want lin-witness-fixture", got)
	}
	if independent && (!initRes.Independence.Qualified() || initRes.Custody.WitnessDeviceID == initRes.Custody.PGDataDeviceID) {
		t.Fatalf("independent witness init must qualify on distinct device: indep=%+v custody=%+v", initRes.Independence, initRes.Custody)
	}

	// Re-enrollment on the same dir or a fresh dir is refused (no reset).
	if err := env.runWitnessJSON(t, nil, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err == nil || !strings.Contains(err.Error(), "re-enrollment is refused") {
		t.Fatalf("second init on same dir err = %v", err)
	}
	freshDir := filepath.Join(filepath.Dir(env.witnessDir), "wit-reset-attempt")
	if err := env.runWitnessJSON(t, nil, "init", "--witness-dir", freshDir, "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err == nil || !strings.Contains(err.Error(), "re-enrollment is refused") {
		t.Fatalf("re-enrollment onto fresh dir err = %v", err)
	}
	if _, err := os.Stat(freshDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused re-enrollment must not create target directory %s: %v", freshDir, err)
	}

	// Status after enrollment reports verified (when on separate device) and
	// sealed closes work purely from [store] authority_witness_dir.
	if err := env.runWitnessJSON(t, &st, "status"); err != nil {
		t.Fatalf("status after init: %v", err)
	}
	if !st.Enrolled || st.EnrolledWitnessID != initRes.WitnessID || st.WitnessID != initRes.WitnessID || !st.WritersAllowed {
		t.Fatalf("status after init: %+v", st)
	}
	if independent && (!st.AuthorityVerified || !st.Verified) {
		t.Fatalf("expected verified status on independent device: %+v", st)
	}

	t1 := env.create(t, "close via config authority_witness_dir")
	t2 := env.create(t, "cold copy replay via CLI")
	t3 := env.create(t, "close after CLI release")
	if err := env.close(t1); err != nil {
		t.Fatalf("close via [store] authority_witness_dir: %v", err)
	}

	// Cold PGDATA copy loses t2's sealed close -> CLI verify latches STOPPED and
	// replays read/repair-only (staying STOPPED) -> CLI release reopens at fence 2.
	snapDir := env.snapshotPGData(t, "pgdata-cli-verify")
	if err := env.close(t2); err != nil {
		t.Fatalf("close %s: %v", t2, err)
	}
	env.restorePGData(t, snapDir, "pgdata-before-cli-verify")
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t2+"';"); got != "open" {
		t.Fatalf("%s status after cold copy = %q, want open", t2, got)
	}

	var vres storeWitnessVerifyResult
	if err := env.runWitnessJSON(t, &vres, "verify", "--by", "alice"); err != nil {
		t.Fatalf("store witness verify after cold copy: %v (%+v)", err, vres)
	}
	if !vres.OK || vres.Mode != "verify_restore" || !vres.ContinuityProved || vres.Barrier != waitauthority.BarrierStopped {
		t.Fatalf("unexpected verify result: %+v", vres)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+t2+"';"); got != "closed" {
		t.Fatalf("%s after CLI verify replay = %q, want closed", t2, got)
	}
	// Release refuses when any confirmation flag is omitted.
	if err := env.runWitnessJSON(t, nil, "release", "--confirm-isolation", "--confirm-clock-config", "--by", "alice"); err == nil {
		t.Fatal("release without --confirm-indeterminate-owned must fail")
	}
	var relRes storeWitnessReleaseResult
	if err := env.runWitnessJSON(t, &relRes, "release", "--confirm-isolation", "--confirm-clock-config", "--confirm-indeterminate-owned", "--by", "alice"); err != nil {
		t.Fatalf("store witness release: %v", err)
	}
	if relRes.FenceTerm != 2 || relRes.Barrier != waitauthority.BarrierActive || relRes.WitnessID != initRes.WitnessID || relRes.Operator != "alice" {
		t.Fatalf("unexpected release result: %+v", relRes)
	}
	if err := env.close(t3); err != nil {
		t.Fatalf("close after CLI release: %v", err)
	}
	if got := env.sql(t, "SELECT fence_term FROM qm_auth.close_proofs WHERE task_id = '"+t3+"';"); got != "2" {
		t.Fatalf("%s close proof fence_term = %q, want 2", t3, got)
	}

	// Fenced maintenance check: under `store reopen fence`, status and verify run
	// read-only on the maintenance connection without opening any writer role,
	// while init and release refuse fail-closed.
	closeRuntimeStores()
	cli := &reopenCLIFixture{fx: env.fx, flags: env.storeFlags()}
	var barrier postgres.Barrier
	if err := cli.runJSON(t, &barrier, "fence", "--reason", "fenced witness maintenance check"); err != nil {
		t.Fatalf("store reopen fence: %v", err)
	}
	if err := env.runWitnessJSON(t, &st, "status"); err != nil {
		t.Fatalf("fenced store witness status: %v", err)
	}
	if st.WritersAllowed || st.Verified {
		t.Fatalf("fenced status must report writers_allowed=false and verified=false: %+v", st)
	}
	if independent && !st.AuthorityVerified {
		t.Fatalf("fenced status on matching independent witness must report authority_verified=true: %+v", st)
	}
	verr := env.runWitnessJSON(t, &vres, "verify", "--by", "alice")
	if independent {
		if verr != nil || !vres.OK || vres.Mode != "fenced_maintenance_readonly" || vres.WritersAllowed || !vres.AuthorityVerified {
			t.Fatalf("fenced verify on matching independent witness = (%+v, %v)", vres, verr)
		}
	} else if verr == nil {
		t.Fatalf("fenced verify on same-device fixture must refuse: %+v", vres)
	}
	if err := env.runWitnessJSON(t, nil, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); !errors.Is(err, postgres.ErrRestoreBarrier) {
		t.Fatalf("fenced init err = %v, want ErrRestoreBarrier", err)
	}
	if err := env.runWitnessJSON(t, nil, "release", "--confirm-isolation", "--confirm-clock-config", "--confirm-indeterminate-owned", "--by", "alice"); !errors.Is(err, postgres.ErrRestoreBarrier) {
		t.Fatalf("fenced release err = %v, want ErrRestoreBarrier", err)
	}
	if got := env.sql(t, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename IN ('qm_app', 'qm_worker', 'qm_authority');"); got != "0" {
		t.Fatalf("fenced witness operations must open zero writer sessions, found %s", got)
	}
}

// TestStoreAuthorityWitnessPreClosePreflightNoSideEffects proves that on the
// real Postgres store, a refused close (unconfigured, unenrolled, corrupt,
// missing, impostor, STOPPED, or wait-authority-governed) leaves zero stray
// VERIFY notes, zero label removals, and zero verifier invocations on the open
// task.
func TestStoreAuthorityWitnessPreClosePreflightNoSideEffects(t *testing.T) {
	env := newAuthorityWitnessTestEnv(t)
	ctx := context.Background()

	newLabeledTask := func(title string, withAutoresearch bool) string {
		t.Helper()
		id := env.create(t, title)
		if err := (Beads{}).SetLabel(id, LabelRollingOut, true); err != nil {
			t.Fatalf("add rolling-out: %v", err)
		}
		if withAutoresearch {
			if err := (Beads{}).SetLabel(id, autoresearchRunningLabel, true); err != nil {
				t.Fatalf("add autoresearch:running: %v", err)
			}
		}
		return id
	}
	assertUntouched := func(id, label string, wantLabels ...string) {
		t.Helper()
		if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+id+"';"); got != "open" {
			t.Fatalf("%s (%s): status = %q, want open", id, label, got)
		}
		if got := env.sql(t, "SELECT count(*) FROM qm_core.task_notes WHERE task_id = '"+id+"';"); got != "0" {
			t.Fatalf("%s (%s): expected 0 notes after refused close, got %s", id, label, got)
		}
		if got := env.sql(t, "SELECT count(*) FROM qm_core.journal_entries;"); got != "0" {
			t.Fatalf("%s (%s): expected 0 autonomy journal rows after refused close, got %s", id, label, got)
		}
		for _, wantLbl := range wantLabels {
			if got := env.sql(t, fmt.Sprintf("SELECT count(*) FROM qm_core.task_labels WHERE task_id = '%s' AND label = '%s';", id, wantLbl)); got != "1" {
				t.Fatalf("%s (%s): label %q was mutated/removed on refused close (count=%s)", id, label, wantLbl, got)
			}
		}
	}

	taskID := newLabeledTask("preflight zero-mutation target", false)
	arTaskID := newLabeledTask("preflight autoresearch target", true)
	verifyCalls := 0
	// Use the REAL liveCloseEnv.enforce (no stubbing) with default autonomy
	// level 4 (>= class 3) so any call to enforce before preflight would write
	// to qm_core.journal_entries and trip the zero-journal assertion above.
	workerClose := func(id string, skipARCheck bool) error {
		cenv := liveCloseEnv(env.cfg)
		if skipARCheck {
			cenv.checkAutoresearchClean = func(Bead) error { return nil }
		}
		cenv.verify = func(string, string) (string, error) {
			verifyCalls++
			return passOut, nil
		}
		return closeBead(env.cfg, cenv, id, "worker close attempt", "worker", io.Discard)
	}
	opCloseSkipAR := func(id string) error {
		cenv := liveCloseEnv(env.cfg)
		cenv.checkAutoresearchClean = func(Bead) error { return nil }
		return closeBead(env.cfg, cenv, id, "operator close attempt", "alice", io.Discard)
	}

	// 1. Unconfigured witness (env unset, config unset).
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
	env.restart()
	if err := env.close(taskID); !errors.Is(err, errAuthorityWitnessNotConfigured) {
		t.Fatalf("unconfigured operator close err = %v", err)
	}
	assertUntouched(taskID, "unconfigured/operator", LabelRollingOut)
	if err := opCloseSkipAR(arTaskID); !errors.Is(err, errAuthorityWitnessNotConfigured) {
		t.Fatalf("unconfigured autoresearch operator close err = %v", err)
	}
	assertUntouched(arTaskID, "unconfigured/autoresearch", LabelRollingOut, autoresearchRunningLabel)
	if err := workerClose(taskID, false); !errors.Is(err, errAuthorityWitnessNotConfigured) {
		t.Fatalf("unconfigured worker close err = %v", err)
	}
	assertUntouched(taskID, "unconfigured/worker", LabelRollingOut)

	// 2. Configured but not enrolled.
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], env.witnessDir)
	env.restart()
	if err := env.close(taskID); !errors.Is(err, errAuthorityNotEnrolled) {
		t.Fatalf("unenrolled operator close err = %v", err)
	}
	assertUntouched(taskID, "unenrolled/operator", LabelRollingOut)
	if err := workerClose(arTaskID, true); !errors.Is(err, errAuthorityNotEnrolled) {
		t.Fatalf("unenrolled worker close err = %v", err)
	}
	assertUntouched(arTaskID, "unenrolled/worker", LabelRollingOut, autoresearchRunningLabel)

	// Seed a wait-authority-governed task in qm_auth before witness enrollment
	// so state_root stays valid and preflight catches authority_governed_task.
	govTask := newLabeledTask("wait-authority governed task", false)
	rt := env.runtime(t)
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		t.Fatalf("authorityDB: %v", err)
	}
	idRow, err := authDB.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	authStore, err := postgres.NewAuthorityStore(ctx, authDB, idRow.InstallationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	seed := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    idRow.InstallationID,
		HistoryLineage:    idRow.HistoryLineage,
		Epoch:             1,
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        waitauthority.ProtocolVersion,
		FenceTerm:         1,
		Barrier:           waitauthority.BarrierActive,
		LastTimeHighWater: time.Now().UTC().Truncate(time.Microsecond),
	})
	seed.Beads[govTask] = &waitauthority.BeadRecord{
		BeadID:      govTask,
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusOpen,
	}
	if err := authStore.SeedSnapshot(ctx, seed); err != nil {
		t.Fatalf("SeedSnapshot with governed task: %v", err)
	}

	// Enroll witness.
	if _, err := rt.enrollAuthorityWitness(ctx, env.witnessDir, "alice"); err != nil {
		t.Fatalf("enrollAuthorityWitness: %v", err)
	}
	logPath := filepath.Join(env.witnessDir, "authority-witness.log")
	goodLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Torn/corrupt witness.
	if err := os.WriteFile(logPath, goodLog[:len(goodLog)-4], 0o600); err != nil {
		t.Fatal(err)
	}
	env.restart()
	if err := env.close(taskID); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("corrupt witness close err = %v", err)
	}
	assertUntouched(taskID, "corrupt/operator", LabelRollingOut)

	// 4. Missing witness.
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	env.restart()
	if err := workerClose(taskID, false); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("missing witness worker close err = %v", err)
	}
	assertUntouched(taskID, "missing/worker", LabelRollingOut)

	// Restore intact log.
	if err := os.WriteFile(logPath, goodLog, 0o600); err != nil {
		t.Fatal(err)
	}
	env.restart()

	// 5. Authority-governed task (qm_auth.task_authority row) refuses in preflight.
	if err := env.close(govTask); err == nil || !strings.Contains(err.Error(), "governed by the wait authority") {
		t.Fatalf("governed task close err = %v", err)
	}
	assertUntouched(govTask, "governed/operator", LabelRollingOut)

	// 6. STOPPED barrier after unreplayable cold restore leaves zero notes/labels.
	backupDir := env.snapshotPGData(t, "pgdata-preflight-stopped")
	lostTask := env.create(t, "created and closed after backup")
	if err := env.close(lostTask); err != nil {
		t.Fatalf("close %s: %v", lostTask, err)
	}
	env.restorePGData(t, backupDir, "pgdata-before-preflight-stopped")
	if err := env.close(taskID); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("stopped operator close err = %v", err)
	}
	assertUntouched(taskID, "stopped/operator", LabelRollingOut)
	if err := workerClose(arTaskID, true); !errors.Is(err, errAuthorityStopped) {
		t.Fatalf("stopped worker close err = %v", err)
	}
	assertUntouched(arTaskID, "stopped/worker", LabelRollingOut, autoresearchRunningLabel)

	if verifyCalls != 0 {
		t.Fatalf("preflight refusal must skip verifier execution, got %d calls", verifyCalls)
	}
}
