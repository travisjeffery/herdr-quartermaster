package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestStoreRollbackCheckCLIUsageAndValidation(t *testing.T) {
	t.Run("help lists rollback-check", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil {
			t.Fatalf("store help: %v", err)
		}
		if !strings.Contains(out.String(), "quartermaster store rollback-check") {
			t.Fatalf("store help missing rollback-check:\n%s", out.String())
		}

		out.Reset()
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"rollback-check", "--help"}); err != nil {
			t.Fatalf("store rollback-check --help: %v", err)
		}
		for _, want := range []string{"inflight_runs", "tap_ttl_window", "autonomy_parity", "event_sequence", "task_id_prefixes", "--event-consumer-reset"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("rollback-check usage missing %q:\n%s", want, out.String())
			}
		}
	})

	t.Run("rejects bad arguments and missing state dir", func(t *testing.T) {
		if err := storeRollbackCheckCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"extra-pos"}); err == nil || !strings.Contains(err.Error(), "no positional arguments") {
			t.Fatalf("positional arg err = %v, want rejection", err)
		}
		if err := storeRollbackCheckCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"--event-consumer-reset", "   "}); err == nil || !strings.Contains(err.Error(), "non-empty note") {
			t.Fatalf("empty consumer reset err = %v, want rejection", err)
		}
		if err := storeRollbackCheckCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"--legacy-prefix", "---"}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("empty legacy prefix err = %v, want rejection", err)
		}
		if err := storeRollbackCheckCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"--since", "2026-01-01T00:00:00Z"}); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Fatalf("disallowed --since err = %v, want unknown flag rejection", err)
		}
		missingState := filepath.Join(t.TempDir(), "does-not-exist")
		if err := storeRollbackCheckCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"--from-state", missingState}); err == nil || !strings.Contains(err.Error(), "legacy state directory") {
			t.Fatalf("missing state dir err = %v, want rejection", err)
		}
	})

	t.Run("clock skew and corrupt legacy files fail closed", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
		future := now.Add(3 * time.Minute)
		c := evaluateRollbackTapTTLCheck(now, postgres.RollbackSnapshot{
			LastWriteAt:     &future,
			LastWriteSource: "qm_core.tasks",
		})
		if c.OK || !strings.Contains(c.Detail, "clock skew") {
			t.Fatalf("future last_write_at = %+v, want clock skew FAIL", c)
		}

		c2 := evaluateRollbackTapTTLCheck(now, postgres.RollbackSnapshot{
			ImportCompletedAt: &future,
		})
		if c2.OK || !strings.Contains(c2.Detail, "clock skew") {
			t.Fatalf("future import_completed_at = %+v, want clock skew FAIL", c2)
		}

		corruptState := t.TempDir()
		if err := os.WriteFile(filepath.Join(corruptState, "autonomy.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readLegacyAutonomyForRollback(corruptState); err == nil {
			t.Fatalf("expected corrupt autonomy.json to fail closed")
		}
		if err := os.MkdirAll(filepath.Join(corruptState, "events"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corruptState, "events", "meta.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readLegacyEventLatestSeqForRollback(corruptState); err == nil {
			t.Fatalf("expected corrupt events/meta.json to fail closed")
		}

		// Unsupported meta version and negative latest_seq fail closed.
		if err := os.WriteFile(filepath.Join(corruptState, "events", "meta.json"), []byte(`{"v":99,"latest_seq":5}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readLegacyEventLatestSeqForRollback(corruptState); err == nil || !strings.Contains(err.Error(), "unsupported event log meta version") {
			t.Fatalf("unsupported meta version err = %v, want failure", err)
		}
		if err := os.WriteFile(filepath.Join(corruptState, "events", "meta.json"), []byte(`{"v":1,"latest_seq":-1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readLegacyEventLatestSeqForRollback(corruptState); err == nil || !strings.Contains(err.Error(), "negative latest_seq") {
			t.Fatalf("negative latest_seq err = %v, want failure", err)
		}

		// Malformed segment bounds (first > last or first == 0) are ignored while valid segments count.
		segState := t.TempDir()
		evDir := filepath.Join(segState, "events")
		if err := os.MkdirAll(evDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(evDir, "meta.json"), []byte(`{"v":1,"latest_seq":3}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{
			"seg-00000000000000000050-00000000000000000010.jsonl", // inverted (first > last)
			"seg-00000000000000000000-00000000000000000099.jsonl", // zero first seq
			"seg-00000000000000000001-00000000000000000007.jsonl", // valid
		} {
			if err := os.WriteFile(filepath.Join(evDir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		seq, hasMeta, err := readLegacyEventLatestSeqForRollback(segState)
		if err != nil || !hasMeta || seq != 7 {
			t.Fatalf("readLegacyEventLatestSeqForRollback(segments) = (%d, %v, %v), want (7, true, nil)", seq, hasMeta, err)
		}
	})
}

func TestStoreRollbackCheckDoltServerAndShimBypassPrefixResolution(t *testing.T) {
	t.Run("dolt server config table issue_prefix", func(t *testing.T) {
		f := func(s string) mysqlField { return mysqlField{valid: true, val: s} }
		srv := startFakeMySQLServer(t, "mysql_native_password", "", true, func(q string) ([]string, [][]mysqlField, string) {
			if strings.Contains(q, "issue_prefix") {
				return []string{"value"}, [][]mysqlField{{f("my-proj")}}, ""
			}
			return nil, nil, "unexpected query: " + q
		})
		beadsDir := t.TempDir()
		meta := fmt.Sprintf(`{"backend":"dolt","dolt_mode":"server","dolt_database":"projdb","dolt_server_host":"127.0.0.1","dolt_server_port":%d,"dolt_server_user":"root"}`, srv.port())
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}

		prefix, src, err := resolveLegacyBeadsPrefixForRollback(context.Background(), storeOpsEnv{}.withDefaults(), beadsDir, false, "")
		if err != nil {
			t.Fatalf("resolveLegacyBeadsPrefixForRollback(dolt-server): %v", err)
		}
		if prefix != "my-proj" || src != "dolt-server" {
			t.Fatalf("got (%q, %q), want (my-proj, dolt-server)", prefix, src)
		}
	})

	t.Run("skips quartermaster bd shim on PATH and invokes real bd --readonly", func(t *testing.T) {
		root := t.TempDir()
		beadsDir := filepath.Join(root, "beads")
		shimDirPath := filepath.Join(root, "shim-first")
		realDirPath := filepath.Join(root, "real-second")
		for _, d := range []string{beadsDir, shimDirPath, realDirPath} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// First on PATH: a quartermaster bd shim (carries shimMarker) that fails if executed.
		shimScript := "#!/usr/bin/env bash\n# " + shimMarker + "\necho 'shim must not run' >&2\nexit 99\n"
		if err := os.WriteFile(filepath.Join(shimDirPath, "bd"), []byte(shimScript), 0o700); err != nil {
			t.Fatal(err)
		}
		// Second on PATH: real bd stub enforcing --readonly, asserting ambient
		// BEADS_DOLT_* / BD_* vars were scrubbed for explicit --from-beads, and
		// returning structured info JSON.
		t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
		t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.1")
		t.Setenv("BEADS_DOLT_SERVER_PORT", "1")
		t.Setenv("BEADS_DOLT_SERVER_DATABASE", "wrong_db")
		t.Setenv("BD_DATABASE", "wrong_db")
		realScript := "#!/usr/bin/env bash\nset -euo pipefail\n" +
			"if [[ \"${1:-}\" != \"--readonly\" ]]; then echo 'expected --readonly' >&2; exit 2; fi\n" +
			"if [[ -n \"${BEADS_DOLT_SERVER_MODE:-}${BEADS_DOLT_SERVER_HOST:-}${BEADS_DOLT_SERVER_PORT:-}${BEADS_DOLT_SERVER_DATABASE:-}${BD_DATABASE:-}\" ]]; then\n" +
			"  echo 'ambient BEADS_DOLT_*/BD_* env leaked into explicit --from-beads bd call' >&2\n" +
			"  exit 3\n" +
			"fi\n" +
			"if [[ \"${BEADS_DIR:-}\" != " + strconv.Quote(beadsDir) + " ]]; then echo \"unexpected BEADS_DIR=${BEADS_DIR:-}\" >&2; exit 4; fi\n" +
			"shift\n" +
			"if [[ \"${1:-}\" == \"info\" && \"${2:-}\" == \"--json\" ]]; then\n" +
			"  printf '{\"config\":{\"issue_prefix\":\"my-proj\"}}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 2\n"
		if err := os.WriteFile(filepath.Join(realDirPath, "bd"), []byte(realScript), 0o700); err != nil {
			t.Fatal(err)
		}

		pathEnv := shimDirPath + string(os.PathListSeparator) + realDirPath + string(os.PathListSeparator) + "/bin:/usr/bin"
		env := storeOpsEnv{
			Platform: platformEnv{
				getenv: func(k string) string {
					if k == "PATH" {
						return pathEnv
					}
					return ""
				},
			},
		}.withDefaults()

		prefix, src, err := resolveLegacyBeadsPrefixForRollback(context.Background(), env, beadsDir, false, "")
		if err != nil {
			t.Fatalf("resolveLegacyBeadsPrefixForRollback(shim bypass): %v", err)
		}
		if prefix != "my-proj" || src != "bd-cli" {
			t.Fatalf("got (%q, %q), want (my-proj, bd-cli)", prefix, src)
		}
	})
}

func TestStoreRollbackCheckRefusesUnmarkedForeignCluster(t *testing.T) {
	bins := requireLocalPostgres(t)
	root, err := mkShortTempDir("qmr", storeDefaultPort)
	if err != nil {
		t.Fatalf("mkShortTempDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	pgData := filepath.Join(root, "pg")
	sockDir := filepath.Join(root, "s")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if out, err := runPGCmd(ctx, nil, bins.InitDB, "-D", pgData, "--auth=peer", "--encoding=UTF8", "--data-checksums", "--no-instructions"); err != nil {
		t.Fatalf("initdb foreign cluster: %v\n%s", err, string(out))
	}
	logFile := filepath.Join(root, "pg.log")
	opts := "-c listen_addresses='' -c unix_socket_directories=" + pgConfQuote(sockDir) +
		" -c unix_socket_permissions=0700 -c port=5432 -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c shared_buffers=32MB"
	if out, err := runPGCmd(ctx, nil, bins.PGCtl, "-D", pgData, "-l", logFile, "-w", "-t", "30", "-o", opts, "start"); err != nil {
		t.Fatalf("start foreign cluster: %v\n%s", err, string(out))
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer stopCancel()
		_, _ = runPGCmd(stopCtx, nil, bins.PGCtl, "-D", pgData, "-m", "fast", "-w", "-t", "30", "stop")
	})

	if _, stderr, err := runPGCmdSplit(ctx, nil, "CREATE DATABASE foreign_app;", bins.PSQL,
		"-h", sockDir, "-p", "5432", "-d", "postgres", "-X", "-v", "ON_ERROR_STOP=1"); err != nil {
		t.Fatalf("create foreign_app db: %v (%s)", err, strings.TrimSpace(stderr))
	}

	args := []string{
		"rollback-check",
		"--pgdata", pgData,
		"--config-dir", t.TempDir(),
		"--backup-dir", t.TempDir(),
		"--socket-dir", sockDir,
		"--database", "foreign_app",
		"--port", "5432",
		"--from-state", t.TempDir(),
		"--legacy-prefix", "proj",
	}
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, args); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store rollback-check on foreign cluster err = %v, want ErrForeignInstance", err)
	}
}

func TestStoreRollbackCheckPreconditionsEndToEnd(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	initRes, err := storeInit(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	// Isolated legacy workspace with hyphenated prefix "my-proj".
	snapRoot := t.TempDir()
	beadsDir := filepath.Join(snapRoot, "beads")
	stateDir := filepath.Join(snapRoot, "state")
	binDir := filepath.Join(snapRoot, "bin")
	for _, d := range []string{beadsDir, stateDir, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	baseNow := time.Now().UTC().Truncate(time.Second)
	t0 := baseNow.Add(-45 * time.Minute)
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("1730000001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	tasksJSON, err := json.Marshal([]store.Task{
		{
			ID: "my-proj-1", Title: "Baseline task", Status: store.StatusOpen,
			Priority: 2, Type: "task", CreatedAt: t0, UpdatedAt: t0,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "tasks.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "ready.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "memories.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Strict --readonly bd stub supporting both importer commands and rollback-check prefix inspection.
	bdStub := "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"if [[ \"${1:-}\" != \"--readonly\" ]]; then echo \"expected --readonly\" >&2; exit 2; fi\n" +
		"shift\n" +
		"case \"${1:-}\" in\n" +
		"  list) cat " + strconv.Quote(filepath.Join(snapRoot, "tasks.json")) + " ;;\n" +
		"  ready) cat " + strconv.Quote(filepath.Join(snapRoot, "ready.json")) + " ;;\n" +
		"  memories) cat " + strconv.Quote(filepath.Join(snapRoot, "memories.json")) + " ;;\n" +
		"  info) printf '{\"config\":{\"issue_prefix\":\"my-proj\"}}\\n' ;;\n" +
		"  config) printf 'my-proj\\n' ;;\n" +
		"  *) echo \"unexpected bd subcommand: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(bdStub), 0o700); err != nil {
		t.Fatal(err)
	}
	// Also place a quartermaster bd shim ahead of real bd to prove rollback-check skips shims.
	shimDirPath := filepath.Join(snapRoot, "shims")
	if err := os.MkdirAll(shimDirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shimDirPath, "bd"), []byte("#!/usr/bin/env bash\n# "+shimMarker+"\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Populate legacy stateDir with baseline event (seq=1) and autonomy level=5.
	ctx := context.Background()
	leg, err := legacy.Open(legacy.Config{StateDir: stateDir, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	if _, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind: store.EventKindRunCreated, Audience: []string{"desk"}, Subject: store.EventSubject{Bead: "my-proj-1"}, Text: "baseline",
	}); err != nil {
		t.Fatal(err)
	}
	baseLvl := 5
	if err := leg.Ops().SaveAutonomy(ctx, store.AutonomyState{Level: &baseLvl}); err != nil {
		t.Fatal(err)
	}
	// Remove events/lock created by legacy.Open write so we can prove rollback-check never creates it.
	_ = os.Remove(filepath.Join(stateDir, "events", "lock"))

	commonArgs := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}

	// Run real store import with binDir first (importer invokes bd directly).
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var impOut bytes.Buffer
	impArgs := append([]string{"import", "--from-beads", beadsDir, "--from-state", stateDir, "--from-snapshot", "--json"}, commonArgs...)
	if err := storeCmd(storeOpsEnv{Stdout: &impOut, Stderr: &bytes.Buffer{}}, impArgs); err != nil {
		t.Fatalf("store import: %v\nout:\n%s", err, impOut.String())
	}

	// Prepend the quartermaster shim ahead of binDir for all rollback-check runs,
	// mirroring a live `[store] backend = "postgres"` shell environment.
	t.Setenv("PATH", shimDirPath+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Snapshot legacy files to prove rollback-check never mutates them.
	legacyFiles := []string{
		filepath.Join(beadsDir, "metadata.json"),
		filepath.Join(stateDir, "autonomy.json"),
		filepath.Join(stateDir, "events", "meta.json"),
		filepath.Join(stateDir, "events", "log.jsonl"),
	}
	legacyHashesBefore := map[string]string{}
	for _, p := range legacyFiles {
		legacyHashesBefore[p] = testFileSHA256(t, p)
	}

	runCheckJSON := func(t *testing.T, evalNow time.Time, extra ...string) (storeRollbackCheckReport, error) {
		t.Helper()
		var out bytes.Buffer
		args := append([]string{"rollback-check", "--from-beads", beadsDir, "--from-state", stateDir, "--json"}, commonArgs...)
		args = append(args, extra...)
		err := storeCmd(storeOpsEnv{
			Stdout: &out,
			Stderr: &bytes.Buffer{},
			Now:    func() time.Time { return evalNow },
		}, args)
		var rep storeRollbackCheckReport
		if jerr := json.Unmarshal(out.Bytes(), &rep); jerr != nil {
			t.Fatalf("decode rollback-check JSON failed (%v): raw=%s (cmd err=%v)", jerr, out.String(), err)
		}
		return rep, err
	}

	checkStatus := func(t *testing.T, rep storeRollbackCheckReport, name string) storeCheckResult {
		t.Helper()
		for _, c := range rep.Checks {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("check %q not found in %+v", name, rep.Checks)
		return storeCheckResult{}
	}

	// 1. Passing case (pre-write, immediately after import).
	t.Run("passing_pre_write_immediately_after_import", func(t *testing.T) {
		rep, err := runCheckJSON(t, time.Now().UTC().Add(time.Second))
		if err != nil || !rep.OK {
			t.Fatalf("expected pre-write rollback-check PASS, got ok=%v err=%v checks=%+v", rep.OK, err, rep.Checks)
		}
		if rep.LegacyPrefix != "my-proj" || rep.LegacyPrefixSource != "bd-cli" {
			t.Errorf("legacy prefix = (%q, %q), want (my-proj, bd-cli)", rep.LegacyPrefix, rep.LegacyPrefixSource)
		}
		if len(rep.LostByDesign) == 0 {
			t.Errorf("expected non-empty lost_by_design summary")
		}
		// Prove legacy files were untouched and events/lock was not created.
		for _, p := range legacyFiles {
			if after := testFileSHA256(t, p); after != legacyHashesBefore[p] {
				t.Fatalf("rollback-check mutated legacy file %s", p)
			}
		}
		if _, statErr := os.Stat(filepath.Join(stateDir, "events", "lock")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("rollback-check created events/lock: %v", statErr)
		}
	})

	// Open real Postgres operational stores as qm_app for PG-era writes.
	appDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              initRes.Paths.SocketDir,
		Port:                   initRes.Paths.Port,
		Database:               initRes.Paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: initRes.InstallationID,
	})
	if err != nil {
		t.Fatalf("open qm_app: %v", err)
	}
	defer appDB.Close()

	taskStore, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: "operator"})
	if err != nil {
		t.Fatalf("NewTaskStore: %v", err)
	}
	eventStore, err := postgres.NewEventStore(appDB, postgres.EventStoreConfig{
		CursorKeyPath: filepath.Join(snapRoot, "cursor.key"),
	})
	if err != nil {
		t.Fatalf("NewEventStore: %v", err)
	}
	runStore := postgres.NewRunStore(appDB, postgres.OperationalOptions{})
	opsStore := postgres.NewOpsStore(appDB, postgres.OperationalOptions{})

	// 2. In-flight job fails closed, then passes once terminal.
	var jobSpec store.JobSpec
	t.Run("fail_inflight_job_then_drain", func(t *testing.T) {
		writeNow := time.Now().UTC().Truncate(time.Microsecond)
		jobSpec = store.JobSpec{
			Version: 1,
			Key:     "key-job-01",
			Request: store.JobRequest{
				Verb:   "STATUS",
				Target: "my-proj-1",
				By:     "operator",
			},
			CreatedAt: writeNow,
		}
		jv, _, err := runStore.CreateJob(ctx, jobSpec)
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		jobSpec.ID = jv.Job
		rep, err := runCheckJSON(t, writeNow.Add(20*time.Minute))
		if err == nil || rep.OK {
			t.Fatalf("expected rollback-check FAIL with in-flight job, got ok=%v err=%v", rep.OK, err)
		}
		c := checkStatus(t, rep, "inflight_runs")
		if c.OK || !strings.Contains(c.Detail, "job:"+jobSpec.ID) {
			t.Fatalf("inflight_runs = %+v, want FAIL naming job:%s", c, jobSpec.ID)
		}

		// Finish the job.
		if err := runStore.AppendJobEvent(ctx, jobSpec, store.JobEvent{
			At:      writeNow.Add(time.Second),
			Kind:    store.JobEventDone,
			Bead:    "my-proj-1",
			Summary: "finished",
		}); err != nil {
			t.Fatalf("AppendJobEvent(done): %v", err)
		}
		rep, _ = runCheckJSON(t, writeNow.Add(20*time.Minute))
		if c := checkStatus(t, rep, "inflight_runs"); !c.OK {
			t.Fatalf("expected inflight_runs PASS after job done, got %+v", c)
		}
	})

	// 3. In-flight delegation fails closed, then passes once terminal.
	t.Run("fail_inflight_delegation_then_drain", func(t *testing.T) {
		writeNow := time.Now().UTC().Truncate(time.Microsecond)
		dlg, err := runStore.CreateDelegation(ctx, store.DelegationRequest{
			Goal:      "verify rollback guard",
			Bead:      "my-proj-1",
			CreatedBy: "operator",
		}, writeNow)
		if err != nil {
			t.Fatalf("CreateDelegation: %v", err)
		}
		rep, err := runCheckJSON(t, writeNow.Add(20*time.Minute))
		if err == nil || rep.OK {
			t.Fatalf("expected rollback-check FAIL with in-flight delegation, got ok=%v err=%v", rep.OK, err)
		}
		c := checkStatus(t, rep, "inflight_runs")
		if c.OK || !strings.Contains(c.Detail, "delegation:"+dlg.ID) {
			t.Fatalf("inflight_runs = %+v, want FAIL naming delegation:%s", c, dlg.ID)
		}

		if _, err := runStore.ReplyDelegation(ctx, dlg.ID, store.DelegationReply{
			State:   store.RunStateDone,
			Summary: "completed",
			By:      "operator",
		}, writeNow.Add(time.Second)); err != nil {
			t.Fatalf("ReplyDelegation: %v", err)
		}
		rep, _ = runCheckJSON(t, writeNow.Add(20*time.Minute))
		if c := checkStatus(t, rep, "inflight_runs"); !c.OK {
			t.Fatalf("expected inflight_runs PASS after delegation done, got %+v", c)
		}
	})

	// 4. Last PG write < 15m ago AND unexpired PG tap nonce fail tap_ttl_window.
	t.Run("fail_tap_ttl_window_recent_write_and_unexpired_nonce", func(t *testing.T) {
		writeNow := time.Now().UTC().Truncate(time.Microsecond)
		if alreadySpent, err := opsStore.ConsumeTapNonce(ctx, "nonce-pg-01", writeNow.Add(15*time.Minute), writeNow); err != nil || alreadySpent {
			t.Fatalf("ConsumeTapNonce = (spent=%v, %v), want (false, nil)", alreadySpent, err)
		}
		// 5 minutes after write: both age < 15m and unexpired nonce fail closed.
		rep, err := runCheckJSON(t, writeNow.Add(5*time.Minute))
		if err == nil || rep.OK {
			t.Fatalf("expected rollback-check FAIL within 15m tap TTL, got ok=%v err=%v", rep.OK, err)
		}
		c := checkStatus(t, rep, "tap_ttl_window")
		if c.OK || !strings.Contains(c.Detail, "15m0s tap nonce TTL") || !strings.Contains(c.Detail, "unexpired") {
			t.Fatalf("tap_ttl_window = %+v, want FAIL naming TTL + unexpired nonce", c)
		}

		// 16 minutes after write: past 15m TTL and nonce expired -> passes.
		rep, _ = runCheckJSON(t, writeNow.Add(16*time.Minute))
		if c := checkStatus(t, rep, "tap_ttl_window"); !c.OK {
			t.Fatalf("expected tap_ttl_window PASS after 16m, got %+v", c)
		}
	})

	// 5. Autonomy divergence (stop latch, level, breaker, lease) fails closed and exposes RO posture,
	// even while QUARTERMASTER_STORE=postgres is active in the environment.
	t.Run("fail_autonomy_parity_stop_level_breakers_leases", func(t *testing.T) {
		t.Setenv(storeBackendEnv, storeBackendPG)
		writeNow := time.Now().UTC().Truncate(time.Microsecond)
		pgLvl := 4
		prevLvl := 5
		leaseUntil := writeNow.Add(4 * time.Hour)
		breakerAt := writeNow.Add(-2 * time.Minute)

		if err := opsStore.SetAutonomyStopped(ctx, true, writeNow); err != nil {
			t.Fatalf("SetAutonomyStopped: %v", err)
		}
		if err := opsStore.SaveAutonomy(ctx, store.AutonomyState{
			Level: &pgLvl,
			Leases: map[string]store.AutonomyLease{
				"":          {Level: 8, Until: leaseUntil, Prev: &prevLvl},
				"my-proj-1": {Level: 8, Until: leaseUntil, Prev: &pgLvl},
			},
			Breakers: map[string]store.AutonomyBreaker{
				"":          {At: breakerAt, Reason: "global safety stop"},
				"my-proj-1": {At: breakerAt, Reason: "3 failed checks"},
			},
		}); err != nil {
			t.Fatalf("SaveAutonomy: %v", err)
		}

		// Check human output also renders the read-only PG breakers and leases.
		var humanOut bytes.Buffer
		humanArgs := append([]string{"rollback-check", "--from-beads", beadsDir, "--from-state", stateDir}, commonArgs...)
		humanErr := storeCmd(storeOpsEnv{
			Stdout: &humanOut,
			Stderr: &bytes.Buffer{},
			Now:    func() time.Time { return writeNow.Add(20 * time.Minute) },
		}, humanArgs)
		if humanErr == nil {
			t.Fatalf("expected human rollback-check to fail on autonomy divergence")
		}
		for _, want := range []string{"[FAIL] autonomy_parity:", "postgres autonomy:", "breaker <global>:", "breaker my-proj-1:", "lease <global>:", "lease my-proj-1:"} {
			if !strings.Contains(humanOut.String(), want) {
				t.Errorf("human output missing %q:\n%s", want, humanOut.String())
			}
		}

		// Verify JSON exposes all four autonomy mismatch dimensions and full PG posture.
		rep, err := runCheckJSON(t, writeNow.Add(20*time.Minute))
		if err == nil || rep.OK {
			t.Fatalf("expected JSON rollback-check FAIL on autonomy divergence")
		}
		c := checkStatus(t, rep, "autonomy_parity")
		for _, want := range []string{"stopped: postgres=true legacy=false", "level: postgres=4 legacy=5", "lease <global>", "lease my-proj-1", "breaker <global>", "breaker my-proj-1"} {
			if !strings.Contains(c.Detail, want) {
				t.Errorf("autonomy_parity detail missing %q: %s", want, c.Detail)
			}
		}
		if !rep.Postgres.Autonomy.Stopped || len(rep.Postgres.Autonomy.Breakers) != 2 || len(rep.Postgres.Autonomy.Leases) != 2 {
			t.Fatalf("JSON postgres.autonomy incomplete: %+v", rep.Postgres.Autonomy)
		}

		// Reconcile legacy autonomy.json + autonomy-off to match PG posture -> autonomy_parity passes.
		if err := leg.Ops().SaveAutonomy(ctx, store.AutonomyState{
			Level: &pgLvl,
			Leases: map[string]store.AutonomyLease{
				"":          {Level: 8, Until: leaseUntil, Prev: &prevLvl},
				"my-proj-1": {Level: 8, Until: leaseUntil, Prev: &pgLvl},
			},
			Breakers: map[string]store.AutonomyBreaker{
				"":          {At: breakerAt, Reason: "global safety stop"},
				"my-proj-1": {At: breakerAt, Reason: "3 failed checks"},
			},
		}); err != nil {
			t.Fatalf("reconcile legacy SaveAutonomy: %v", err)
		}
		if err := leg.Ops().SetAutonomyStopped(ctx, true, writeNow); err != nil {
			t.Fatalf("reconcile legacy SetAutonomyStopped: %v", err)
		}
		rep, _ = runCheckJSON(t, writeNow.Add(20*time.Minute))
		if c := checkStatus(t, rep, "autonomy_parity"); !c.OK {
			t.Fatalf("expected autonomy_parity PASS after reconciling legacy files, got %+v", c)
		}
	})

	// 6. PG event max seq > legacy latest_seq fails closed without --event-consumer-reset, passes with it.
	t.Run("fail_event_sequence_without_reset_then_pass_with_documented_reset", func(t *testing.T) {
		writeNow := time.Now().UTC().Truncate(time.Microsecond)
		if _, err := eventStore.Append(ctx, store.ProtocolEvent{
			Kind:     store.EventKindRunCreated,
			Audience: []string{"desk"},
			Subject:  store.EventSubject{Bead: "my-proj-1"},
			Text:     "pg-era event",
		}); err != nil {
			t.Fatalf("eventStore.Append: %v", err)
		}

		rep, err := runCheckJSON(t, writeNow.Add(20*time.Minute))
		if err == nil || rep.OK {
			t.Fatalf("expected rollback-check FAIL when PG event max seq > legacy latest_seq")
		}
		c := checkStatus(t, rep, "event_sequence")
		if c.OK || !strings.Contains(c.Detail, "--event-consumer-reset") {
			t.Fatalf("event_sequence = %+v, want FAIL naming --event-consumer-reset", c)
		}

		// Supplying a documented consumer reset satisfies event_sequence.
		rep, err = runCheckJSON(t, writeNow.Add(20*time.Minute), "--event-consumer-reset", "reset all integer --since pollers to 0")
		if err != nil || !rep.OK {
			t.Fatalf("expected rollback-check PASS with documented reset, got ok=%v err=%v checks=%+v", rep.OK, err, rep.Checks)
		}
		c = checkStatus(t, rep, "event_sequence")
		if !c.OK || rep.EventConsumerResetNote != "reset all integer --since pollers to 0" {
			t.Fatalf("event_sequence = %+v note=%q", c, rep.EventConsumerResetNote)
		}
	})

	// 7. Post-write passing case with matching hyphenated PG-era root + dotted child,
	// verified under both default admin role and --user qm_app, while --user qm_readonly fails closed.
	t.Run("passing_post_write_matching_prefix_and_role_checks", func(t *testing.T) {
		rootTask, err := taskStore.Create(ctx, store.TaskCreateInput{
			Title:    "Matching PG task",
			IDPrefix: "my-proj",
		})
		if err != nil {
			t.Fatalf("Create matching root task: %v", err)
		}
		childTask, err := taskStore.Create(ctx, store.TaskCreateInput{
			Title:  "Matching PG child",
			Parent: rootTask.ID,
		})
		if err != nil {
			t.Fatalf("Create matching child task: %v", err)
		}
		if !strings.HasPrefix(childTask.ID, rootTask.ID+".") {
			t.Fatalf("expected dotted child ID under %s, got %s", rootTask.ID, childTask.ID)
		}

		evalNow := time.Now().UTC().Add(20 * time.Minute)
		for _, role := range []string{"", postgres.RoleApp} {
			extra := []string{"--event-consumer-reset", "reset integer --since consumers"}
			if role != "" {
				extra = append(extra, "--user", role)
			}
			rep, err := runCheckJSON(t, evalNow, extra...)
			if err != nil || !rep.OK {
				t.Fatalf("post-write passing check (role=%q) failed: ok=%v err=%v checks=%+v", role, rep.OK, err, rep.Checks)
			}
			if rep.Postgres.PGEraTaskCount != 2 || len(rep.Postgres.MismatchedPrefixIDs) != 0 {
				t.Fatalf("role=%q task prefix stats = (count=%d mismatched=%v)", role, rep.Postgres.PGEraTaskCount, rep.Postgres.MismatchedPrefixIDs)
			}
		}

		// Human output with --user qm_app must note that qm_auth.* write timestamps were not inspected.
		var appHumanOut bytes.Buffer
		appHumanArgs := append([]string{
			"rollback-check", "--from-beads", beadsDir, "--from-state", stateDir,
			"--user", postgres.RoleApp, "--event-consumer-reset", "reset integer --since consumers",
		}, commonArgs...)
		if err := storeCmd(storeOpsEnv{Stdout: &appHumanOut, Stderr: &bytes.Buffer{}, Now: func() time.Time { return evalNow }}, appHumanArgs); err != nil {
			t.Fatalf("human rollback-check as qm_app failed: %v\n%s", err, appHumanOut.String())
		}
		if !strings.Contains(appHumanOut.String(), "qm_auth.* write timestamps were not inspected") {
			t.Fatalf("human output as qm_app missing qm_auth note:\n%s", appHumanOut.String())
		}

		// qm_readonly must fail closed (cannot read autonomy/jobs/tap_used_nonces).
		var roOut bytes.Buffer
		roArgs := append([]string{"rollback-check", "--from-beads", beadsDir, "--from-state", stateDir, "--user", postgres.RoleReadOnly}, commonArgs...)
		if err := storeCmd(storeOpsEnv{Stdout: &roOut, Stderr: &bytes.Buffer{}, Now: func() time.Time { return evalNow }}, roArgs); err == nil {
			t.Fatalf("expected --user qm_readonly to fail closed")
		}
	})

	// 8. Mismatched PG-era task ID prefixes (fallback t-* AND hyphenated my-proj-sub-*) fail closed.
	t.Run("fail_task_id_prefixes_fallback_t_and_hyphenated_non_legacy", func(t *testing.T) {
		fallbackTask, err := taskStore.Create(ctx, store.TaskCreateInput{
			Title: "Unconfigured repo fallback task",
		})
		if err != nil {
			t.Fatalf("Create fallback task: %v", err)
		}
		if !strings.HasPrefix(fallbackTask.ID, "t-") {
			t.Fatalf("expected fallback t-* ID, got %s", fallbackTask.ID)
		}
		hyphenTask, err := taskStore.Create(ctx, store.TaskCreateInput{
			Title:    "Hyphenated extra-prefix task",
			IDPrefix: "my-proj-sub",
		})
		if err != nil {
			t.Fatalf("Create hyphenated non-legacy task: %v", err)
		}

		evalNow := time.Now().UTC().Add(20 * time.Minute)
		rep, err := runCheckJSON(t, evalNow, "--event-consumer-reset", "reset integer --since consumers")
		if err == nil || rep.OK {
			t.Fatalf("expected rollback-check FAIL on mismatched PG-era task prefixes, got ok=%v err=%v", rep.OK, err)
		}
		c := checkStatus(t, rep, "task_id_prefixes")
		if c.OK {
			t.Fatalf("expected task_id_prefixes FAIL, got %+v", c)
		}
		for _, badID := range []string{fallbackTask.ID, hyphenTask.ID} {
			if !strings.Contains(c.Detail, badID) {
				t.Errorf("task_id_prefixes detail missing offending ID %q: %s", badID, c.Detail)
			}
		}
	})
}

func TestStoreRollbackCheckRealBDPrefixDiscovery(t *testing.T) {
	bdBin, err := realBDBinaryForRollback(storeOpsEnv{}.withDefaults())
	if err != nil {
		t.Skipf("real bd binary not available on PATH: %v", err)
	}
	ws := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	gitInit := exec.CommandContext(ctx, "git", "init", "-q")
	gitInit.Dir = ws
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, string(out))
	}

	bdInit := exec.CommandContext(ctx, bdBin, "init", "--prefix", "real-proj", "--non-interactive")
	bdInit.Dir = ws
	if out, err := bdInit.CombinedOutput(); err != nil {
		t.Skipf("real bd init unavailable in test environment: %v\n%s", err, string(out))
	}

	// Poison ambient BEADS_DOLT_* / BD_* env vars to verify explicit --from-beads
	// (allowAmbientEnv=false) scrubs them before running real bd --readonly.
	t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "127.0.0.1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "1")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "wrong_db")
	t.Setenv("BD_DATABASE", "wrong_db")

	prefix, src, err := resolveLegacyBeadsPrefixForRollback(ctx, storeOpsEnv{}.withDefaults(), filepath.Join(ws, ".beads"), false, "")
	if err != nil {
		t.Fatalf("resolveLegacyBeadsPrefixForRollback(real bd): %v", err)
	}
	if prefix != "real-proj" || src != "bd-cli" {
		t.Fatalf("got (%q, %q), want (real-proj, bd-cli)", prefix, src)
	}
}
