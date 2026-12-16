package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/legacy"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestStoreDivergenceCLIValidation(t *testing.T) {
	t.Run("help lists store divergence", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil {
			t.Fatalf("store help: %v", err)
		}
		if !strings.Contains(out.String(), "quartermaster store divergence") {
			t.Errorf("store help missing divergence entry:\n%s", out.String())
		}
	})

	t.Run("divergence --help shows usage", func(t *testing.T) {
		var out bytes.Buffer
		if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"divergence", "--help"}); err != nil {
			t.Fatalf("store divergence --help: %v", err)
		}
		for _, want := range []string{"quartermaster store divergence", "--allow-domain", "--no-default-allowlist", "source_health", "ticker_heartbeat"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("divergence usage missing %q", want)
			}
		}
	})

	t.Run("rejects positional args and invalid allow-domain values", func(t *testing.T) {
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "extra"}); err == nil || !strings.Contains(err.Error(), "no positional") {
			t.Fatalf("expected positional arg error, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "--allow-domain", ""}); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("expected empty --allow-domain error, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "--allow-domain", "not_a_domain"}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("expected store.ErrInvalidInput for unknown --allow-domain, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "--from-beads", filepath.Join(t.TempDir(), "missing")}); err == nil || !strings.Contains(err.Error(), "--from-beads") {
			t.Fatalf("expected missing --from-beads error, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "--from-beads", ""}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("expected empty --from-beads error, got %v", err)
		}
		if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, []string{"divergence", "--from-state", ""}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("expected empty --from-state error, got %v", err)
		}
	})
}

func TestStoreDivergenceEndToEndCLI(t *testing.T) {
	fx := newEphemeralStoreFixture(t)
	initRes, err := storeInit(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	snapRoot := t.TempDir()
	beadsDir := filepath.Join(snapRoot, "beads")
	stateDir := filepath.Join(snapRoot, "state")
	shimDir := filepath.Join(snapRoot, "shim-bin")
	realDir := filepath.Join(snapRoot, "real-bin")
	for _, d := range []string{beadsDir, stateDir, shimDir, realDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("1730000001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-30 * time.Minute)
	tasksJSON, err := json.Marshal([]store.Task{
		{
			ID: "div-1", Title: "Baseline task", Notes: "n1",
			Status: store.StatusOpen, Priority: 1, Type: "task", Labels: []string{"repo:demo"},
			CreatedAt: t0, UpdatedAt: t0,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	memJSON := `[{"key":"div.mem","value":"baseline"}]`
	if err := os.WriteFile(filepath.Join(snapRoot, "tasks.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "ready.json"), tasksJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapRoot, "memories.json"), []byte(memJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Put a fake Quartermaster shim earlier on PATH and poison BEADS_DOLT_* env
	// vars to verify store divergence skips the shim and scrubs ambient env on
	// explicit --from-beads.
	shimStub := "#!/usr/bin/env bash\n# quartermaster shim\necho 'shim invoked unexpectedly' >&2\nexit 99\n"
	if err := os.WriteFile(filepath.Join(shimDir, "bd"), []byte(shimStub), 0o700); err != nil {
		t.Fatal(err)
	}
	bdStub := "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"if [[ \"${1:-}\" != \"--readonly\" ]]; then echo \"expected --readonly\" >&2; exit 2; fi\n" +
		"if [[ -n \"${BEADS_DOLT_SERVER_MODE:-}\" || -n \"${BD_POISON_TEST:-}\" ]]; then echo \"ambient beads env leaked\" >&2; exit 3; fi\n" +
		"shift\n" +
		"case \"${1:-}\" in\n" +
		"  list) cat " + strconv.Quote(filepath.Join(snapRoot, "tasks.json")) + " ;;\n" +
		"  ready) cat " + strconv.Quote(filepath.Join(snapRoot, "ready.json")) + " ;;\n" +
		"  memories) cat " + strconv.Quote(filepath.Join(snapRoot, "memories.json")) + " ;;\n" +
		"  *) echo \"unexpected bd subcommand: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(realDir, "bd"), []byte(bdStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+realDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "1")
	t.Setenv("BD_POISON_TEST", "1")

	ctx := context.Background()
	leg, err := legacy.Open(legacy.Config{StateDir: stateDir, Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatalf("legacy.Open: %v", err)
	}
	if _, err := leg.Events().Append(ctx, store.ProtocolEvent{
		Kind: store.EventKindRunCreated, Audience: []string{"desk"}, Subject: store.EventSubject{Bead: "div-1"}, Text: "baseline evt",
	}); err != nil {
		t.Fatal(err)
	}
	_ = leg.Close()

	commonArgs := []string{
		"--data-dir", fx.flags.dataDir,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
		"--from-beads", beadsDir,
		"--from-state", stateDir,
	}

	// 1. Run `store import`.
	var impBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &impBuf, Stderr: &bytes.Buffer{}},
		append([]string{"import", "--from-snapshot", "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store import: %v\nout: %s", err, impBuf.String())
	}

	// 2. Immediately after import: `store divergence --json` exits 0 with zero drift & zero noise.
	var cleanBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &cleanBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store divergence clean: %v\nout: %s", err, cleanBuf.String())
	}
	var cleanRep importer.DivergenceReport
	if err := json.Unmarshal(cleanBuf.Bytes(), &cleanRep); err != nil {
		t.Fatalf("parse clean divergence JSON: %v", err)
	}
	if !cleanRep.OK || cleanRep.HasSubstantiveDrift || cleanRep.HasAllowlistedNoise || cleanRep.Baseline.InstallationID != initRes.InstallationID {
		t.Fatalf("unexpected clean divergence report: %+v", cleanRep)
	}

	// 3. Apply only health/heartbeat noise writes via real OpsStore (qm_app).
	appDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open qm_app: %v", err)
	}
	defer appDB.Close()

	ops := postgres.NewOpsStore(appDB, postgres.OperationalOptions{})
	hbAt := now.Add(time.Minute)
	if err := ops.SaveTickerHeartbeat(ctx, store.TickerHeartbeat{LastTick: hbAt}); err != nil {
		t.Fatalf("SaveTickerHeartbeat: %v", err)
	}
	if err := ops.SaveSourceHealth(ctx, store.SourceHealthState{
		Version: 1,
		Sources: map[string]store.SourceHealth{
			SourcePGBackup: {Source: SourcePGBackup, State: store.SourceStateHealthy, LastOKAt: &hbAt},
		},
	}); err != nil {
		t.Fatalf("SaveSourceHealth: %v", err)
	}

	// Default allowlist: exits 0 (OK=true) and reports noise separately!
	var noiseBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &noiseBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store divergence noise-only: %v\nout: %s", err, noiseBuf.String())
	}
	var noiseRep importer.DivergenceReport
	if err := json.Unmarshal(noiseBuf.Bytes(), &noiseRep); err != nil {
		t.Fatalf("parse noise JSON: %v", err)
	}
	if !noiseRep.OK || noiseRep.HasSubstantiveDrift || !noiseRep.HasAllowlistedNoise {
		t.Fatalf("expected OK=true with allowlisted noise only: %+v", noiseRep.Summary)
	}
	if !slices.Equal(noiseRep.Summary.AllowlistedDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("allowlisted names = %v, want [ticker_heartbeat source_health]", noiseRep.Summary.AllowlistedDivergedNames)
	}

	// Strictly read-only --user qm_backup succeeds identically.
	var backupBuf bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &backupBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--user", postgres.RoleBackup, "--json"}, commonArgs...)); err != nil {
		t.Fatalf("store divergence --user qm_backup: %v\nout: %s", err, backupBuf.String())
	}
	var backupRep importer.DivergenceReport
	if err := json.Unmarshal(backupBuf.Bytes(), &backupRep); err != nil {
		t.Fatalf("parse backup role JSON: %v", err)
	}
	if !backupRep.OK || backupRep.Role != postgres.RoleBackup {
		t.Fatalf("unexpected qm_backup report: ok=%v role=%q", backupRep.OK, backupRep.Role)
	}

	// --user qm_app fails closed because it lacks qm_auth read access.
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--user", postgres.RoleApp}, commonArgs...)); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("store divergence --user qm_app err = %v, want store.ErrUnauthorized", err)
	}

	// --no-default-allowlist treats heartbeat & source_health as substantive divergence (exit 1).
	var strictBuf bytes.Buffer
	strictErr := storeCmd(storeOpsEnv{Stdout: &strictBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--no-default-allowlist", "--json"}, commonArgs...))
	var strictExit *exitError
	if !errors.As(strictErr, &strictExit) || strictExit.code != 1 {
		t.Fatalf("expected exit code 1 with --no-default-allowlist, got %v", strictErr)
	}
	var strictRep importer.DivergenceReport
	if err := json.Unmarshal(strictBuf.Bytes(), &strictRep); err != nil {
		t.Fatalf("parse strict JSON: %v", err)
	}
	if strictRep.OK || !slices.Equal(strictRep.Summary.SubstantiveDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("unexpected strict report: ok=%v sub=%v", strictRep.OK, strictRep.Summary.SubstantiveDivergedNames)
	}

	// 4. Add substantive post-cutover writes via real TaskStore (create task, add label, delete memory).
	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: "cli-test"})
	if err != nil {
		t.Fatal(err)
	}
	createdTask, err := ts.Create(ctx, store.TaskCreateInput{Title: "Post-cutover task", Priority: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.SetLabel(ctx, createdTask.ID, "post-label", true); err != nil {
		t.Fatal(err)
	}
	if err := ts.DeleteMemory(ctx, "div.mem"); err != nil {
		t.Fatal(err)
	}

	var divBuf bytes.Buffer
	divErr := storeCmd(storeOpsEnv{Stdout: &divBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence", "--json"}, commonArgs...))
	var divExit *exitError
	if !errors.As(divErr, &divExit) || divExit.code != 1 {
		t.Fatalf("expected exit code 1 on substantive divergence, got %v", divErr)
	}
	var divRep importer.DivergenceReport
	if err := json.Unmarshal(divBuf.Bytes(), &divRep); err != nil {
		t.Fatalf("parse diverged JSON: %v", err)
	}
	if divRep.OK || !divRep.HasSubstantiveDrift || !divRep.HasAllowlistedNoise {
		t.Fatalf("unexpected diverged flags: ok=%v sub=%v noise=%v", divRep.OK, divRep.HasSubstantiveDrift, divRep.HasAllowlistedNoise)
	}
	if !slices.Equal(divRep.Summary.SubstantiveDivergedNames, []string{"tasks", "task_labels", "memories"}) {
		t.Fatalf("substantive diverged names = %v, want [tasks task_labels memories]", divRep.Summary.SubstantiveDivergedNames)
	}
	if !slices.Equal(divRep.Summary.AllowlistedDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("allowlisted diverged names = %v, want [ticker_heartbeat source_health]", divRep.Summary.AllowlistedDivergedNames)
	}

	// Human output separates substantive divergence and allowlisted noise and wraps ErrPostCutoverDivergence.
	var humanBuf bytes.Buffer
	humanErr := storeCmd(storeOpsEnv{Stdout: &humanBuf, Stderr: &bytes.Buffer{}},
		append([]string{"divergence"}, commonArgs...))
	if !errors.Is(humanErr, importer.ErrPostCutoverDivergence) {
		t.Fatalf("human divergence err = %v, want ErrPostCutoverDivergence", humanErr)
	}
	humanOut := humanBuf.String()
	for _, want := range []string{
		"store divergence: DIVERGED",
		"substantive divergence:",
		"allowlisted noise (separate from substantive divergence):",
		"tasks (qm_core.tasks)",
		"task_labels (qm_core.task_labels)",
		"memories (qm_core.memories)",
		"ticker_heartbeat (qm_core.ticker_meta)",
		"source_health (qm_core.source_health)",
	} {
		if !strings.Contains(humanOut, want) {
			t.Errorf("human output missing %q:\n%s", want, humanOut)
		}
	}
}

func TestStoreDivergenceRefusesUnmarkedForeignCluster(t *testing.T) {
	bins := requireLocalPostgres(t)
	root, err := trackedShortTempDir("qmfdiv", storeDefaultPort)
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

	foreignArgs := []string{
		"divergence",
		"--pgdata", pgData,
		"--config-dir", t.TempDir(),
		"--backup-dir", t.TempDir(),
		"--socket-dir", sockDir,
		"--database", "foreign_app",
		"--port", "5432",
		"--from-state", t.TempDir(),
	}
	if err := storeCmd(storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, foreignArgs); !errors.Is(err, postgres.ErrForeignInstance) {
		t.Fatalf("store divergence on unmarked foreign cluster err = %v, want ErrForeignInstance", err)
	}
}
