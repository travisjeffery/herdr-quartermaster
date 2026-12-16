package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

type fakeQueryExecutor struct {
	lastSQL  string
	lastOpts postgres.QueryOptions
	result   postgres.QueryResult
	views    []postgres.ViewInfo
	err      error
	closed   bool
}

func (f *fakeQueryExecutor) Query(_ context.Context, rawSQL string, opts postgres.QueryOptions) (postgres.QueryResult, error) {
	f.lastSQL = rawSQL
	f.lastOpts = opts
	if f.err != nil {
		return postgres.QueryResult{}, f.err
	}
	return f.result, nil
}

func (f *fakeQueryExecutor) ListViews(_ context.Context) ([]postgres.ViewInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.views, nil
}

func TestQueryCmdRegisteredAndHelp(t *testing.T) {
	cmdRegistryConfig(t)

	if _, ok := lookupCommand("query"); !ok {
		t.Fatal("query command is not registered in cmdregistry")
	}
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster query ")
	}) {
		t.Fatalf("registeredCommands missing quartermaster query: %v", registeredCommands())
	}

	// `quartermaster query help` runs through run() without touching main.go switch.
	out := captureStdout(t, func() {
		if err := run([]string{"query", "help"}); err != nil {
			t.Fatalf("run(query help): %v", err)
		}
	})
	if !strings.Contains(out, "qm_readonly") || !strings.Contains(out, "qm_views") {
		t.Fatalf("unexpected query help output:\n%s", out)
	}

	// Read-only telemetry queries are permitted under Layer-2 exec.
	t.Setenv(layerEnv, layerExec)
	outExec := captureStdout(t, func() {
		if err := run([]string{"query", "--help"}); err != nil {
			t.Fatalf("run(query --help) under exec: %v", err)
		}
	})
	if outExec != out {
		t.Fatalf("query --help output under exec differed from help")
	}
}

func TestQueryCmdFlagValidationAndInputs(t *testing.T) {
	newEnv := func(fake *fakeQueryExecutor, stdin string) (queryEnv, *bytes.Buffer, *bytes.Buffer) {
		var stdout, stderr bytes.Buffer
		env := queryEnv{
			Ctx:    context.Background(),
			Stdin:  strings.NewReader(stdin),
			Stdout: &stdout,
			Stderr: &stderr,
			Open: func(context.Context) (queryExecutor, func(), error) {
				return fake, func() { fake.closed = true }, nil
			},
		}
		return env, &stdout, &stderr
	}

	t.Run("missing args returns usage", func(t *testing.T) {
		fake := &fakeQueryExecutor{}
		env, _, _ := newEnv(fake, "")
		err := queryCmd(env, nil)
		if err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("expected usage error, got %v", err)
		}
	})

	t.Run("refuses privileged connection and role flags", func(t *testing.T) {
		for _, args := range [][]string{
			{"--dsn", "postgres://admin@localhost/quartermaster", "SELECT 1"},
			{"--conn", "postgres://admin@localhost/quartermaster", "SELECT 1"},
			{"--user", "qm_authority", "SELECT 1"},
			{"--role", "qm_app", "SELECT 1"},
			{"--host", "127.0.0.1", "SELECT 1"},
			{"--password", "secret", "SELECT 1"},
		} {
			fake := &fakeQueryExecutor{}
			env, _, _ := newEnv(fake, "")
			if err := queryCmd(env, args); err == nil {
				t.Errorf("expected flag rejection for %v, succeeded", args)
			}
			if fake.lastSQL != "" {
				t.Errorf("query executed despite rejected flag %v", args)
			}
		}
	})

	t.Run("rejects invalid limits timeouts formats and conflicting flags", func(t *testing.T) {
		cases := [][]string{
			{"SELECT 1", "--limit", "0"},
			{"SELECT 1", "--limit", "-5"},
			{"SELECT 1", "--limit", "1001"},
			{"SELECT 1", "--timeout", "6s"},
			{"SELECT 1", "--timeout", "0s"},
			{"SELECT 1", "--timeout", "-1s"},
			{"SELECT 1", "--format", "xml"},
			{"SELECT 1", "--format", "table", "--json"},
			{"--views", "SELECT 1"},
			{"--views", "--file", "q.sql"},
			{"--file", "a.sql", "-f", "b.sql"},
			{"--file", "a.sql", "SELECT 1"},
			{"SELECT", "1"},
		}
		for _, args := range cases {
			fake := &fakeQueryExecutor{}
			env, _, _ := newEnv(fake, "")
			if err := queryCmd(env, args); err == nil {
				t.Errorf("expected error for args %v, got nil", args)
			}
		}
	})

	t.Run("interspersed flags after SQL and double-dash comments", func(t *testing.T) {
		fake := &fakeQueryExecutor{
			result: postgres.QueryResult{Columns: []string{"n"}, Rows: [][]any{{int64(1)}}, RowCount: 1},
		}
		env, stdout, _ := newEnv(fake, "")
		if err := queryCmd(env, []string{"SELECT 1 AS n", "--format", "json", "--limit", "50", "--timeout", "2s"}); err != nil {
			t.Fatalf("interspersed flags failed: %v", err)
		}
		if fake.lastSQL != "SELECT 1 AS n" || fake.lastOpts.Limit != 50 || fake.lastOpts.Timeout != 2*time.Second || !fake.closed {
			t.Fatalf("unexpected execution state: sql=%q opts=%+v closed=%v", fake.lastSQL, fake.lastOpts, fake.closed)
		}
		var got postgres.QueryResult
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal json stdout: %v\nraw: %s", err, stdout.String())
		}
		if got.RowCount != 1 {
			t.Fatalf("got RowCount=%d, want 1", got.RowCount)
		}

		// Leading SQL comment passed after -- separator.
		fake2 := &fakeQueryExecutor{
			result: postgres.QueryResult{Columns: []string{"n"}, Rows: [][]any{{int64(2)}}, RowCount: 1},
		}
		env2, _, _ := newEnv(fake2, "")
		sqlWithComment := "-- leading comment\nSELECT 2 AS n"
		if err := queryCmd(env2, []string{"--json", "--", sqlWithComment}); err != nil {
			t.Fatalf("-- separator SQL failed: %v", err)
		}
		if fake2.lastSQL != sqlWithComment {
			t.Fatalf("lastSQL = %q, want %q", fake2.lastSQL, sqlWithComment)
		}
	})

	t.Run("reads SQL from stdin and bounded file", func(t *testing.T) {
		fake := &fakeQueryExecutor{
			result: postgres.QueryResult{Columns: []string{"x"}, Rows: [][]any{{"ok"}}, RowCount: 1},
		}
		env, _, _ := newEnv(fake, "SELECT 'ok' AS x")
		if err := queryCmd(env, []string{"-", "--json"}); err != nil {
			t.Fatalf("stdin dash failed: %v", err)
		}
		if fake.lastSQL != "SELECT 'ok' AS x" {
			t.Fatalf("stdin lastSQL = %q", fake.lastSQL)
		}

		sqlPath := filepath.Join(t.TempDir(), "q.sql")
		if err := os.WriteFile(sqlPath, []byte("SELECT id FROM tasks_v"), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeFile := &fakeQueryExecutor{result: postgres.QueryResult{Columns: []string{"id"}}}
		envFile, _, _ := newEnv(fakeFile, "")
		if err := queryCmd(envFile, []string{"-f", sqlPath, "--format", "table"}); err != nil {
			t.Fatalf("-f file failed: %v", err)
		}
		if fakeFile.lastSQL != "SELECT id FROM tasks_v" {
			t.Fatalf("file lastSQL = %q", fakeFile.lastSQL)
		}

		bigPath := filepath.Join(t.TempDir(), "big.sql")
		if err := os.WriteFile(bigPath, bytes.Repeat([]byte("a"), postgres.MaxQuerySQLBytes+10), 0o600); err != nil {
			t.Fatal(err)
		}
		envBig, _, _ := newEnv(&fakeQueryExecutor{}, "")
		if err := queryCmd(envBig, []string{"--file", bigPath}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for oversized SQL file, got %v", err)
		}
	})
}

func TestQueryCmdFormatsViewsAndByteCap(t *testing.T) {
	sample := postgres.QueryResult{
		Columns: []string{"id", "note", "labels", "empty"},
		Rows: [][]any{
			{"qm-1", "line1\nline2\t\"quoted\",comma", []any{"a", "b"}, nil},
			{"qm-2", "plain", []any{}, "val"},
		},
		RowCount:   2,
		DurationMS: 4,
	}

	for _, format := range []string{"table", "json", "csv", "tsv"} {
		t.Run("format_"+format, func(t *testing.T) {
			fake := &fakeQueryExecutor{result: sample}
			var stdout, stderr bytes.Buffer
			env := queryEnv{
				Ctx:    context.Background(),
				Stdout: &stdout,
				Stderr: &stderr,
				Open:   func(context.Context) (queryExecutor, func(), error) { return fake, nil, nil },
			}
			if err := queryCmd(env, []string{"SELECT 1", "--format", format}); err != nil {
				t.Fatalf("queryCmd(%s): %v", format, err)
			}
			switch format {
			case "json":
				var got postgres.QueryResult
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
					t.Fatalf("invalid json: %v\n%s", err, stdout.String())
				}
				if got.RowCount != 2 || len(got.Columns) != 4 {
					t.Fatalf("unexpected json result: %+v", got)
				}
			case "table":
				out := stdout.String()
				if !strings.Contains(out, "qm-1") || !strings.Contains(out, "NULL") || !strings.Contains(out, "(2 rows)") {
					t.Fatalf("unexpected table output:\n%s", out)
				}
			case "csv":
				recs, err := csv.NewReader(&stdout).ReadAll()
				if err != nil {
					t.Fatalf("invalid csv: %v", err)
				}
				if len(recs) != 3 || recs[0][0] != "id" || recs[1][1] != "line1\nline2\t\"quoted\",comma" {
					t.Fatalf("unexpected csv records: %#v", recs)
				}
			case "tsv":
				lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
				if len(lines) != 3 || !strings.Contains(lines[1], `line1\nline2\t`) {
					t.Fatalf("unexpected tsv lines: %#v", lines)
				}
			}
		})
	}

	// Enforce byte cap strictly across EVERY format even if a runner hands back wide rows.
	wide := postgres.QueryResult{
		Columns: []string{"i", "pad"},
		Rows:    make([][]any, 0, 100),
	}
	for i := range 100 {
		wide.Rows = append(wide.Rows, []any{int64(i), strings.Repeat("x", 120)})
	}
	wide.RowCount = len(wide.Rows)

	const smallCap = 1024
	for _, format := range []string{"json", "table", "csv", "tsv"} {
		t.Run("byte_cap_"+format, func(t *testing.T) {
			fake := &fakeQueryExecutor{result: wide}
			var stdout, stderr bytes.Buffer
			env := queryEnv{
				Ctx:      context.Background(),
				Stdout:   &stdout,
				Stderr:   &stderr,
				MaxBytes: smallCap,
				Open:     func(context.Context) (queryExecutor, func(), error) { return fake, nil, nil },
			}
			if err := queryCmd(env, []string{"SELECT 1", "--format", format}); err != nil {
				t.Fatalf("queryCmd(%s) under byte cap failed: %v", format, err)
			}
			if stdout.Len() > smallCap {
				t.Fatalf("%s stdout = %d bytes, exceeds cap %d", format, stdout.Len(), smallCap)
			}
			switch format {
			case "json":
				var got postgres.QueryResult
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
					t.Fatalf("truncated json invalid: %v", err)
				}
				if !got.Truncated || got.TruncatedReason != postgres.QueryTruncatedByteLimit || got.RowCount == 0 || got.RowCount >= 100 {
					t.Fatalf("unexpected truncated json metadata: %+v", got)
				}
			case "table":
				if !strings.Contains(stdout.String(), "truncated: byte_limit") {
					t.Fatalf("expected byte_limit footer in table output:\n%s", stdout.String())
				}
			case "csv":
				if _, err := csv.NewReader(bytes.NewReader(stdout.Bytes())).ReadAll(); err != nil {
					t.Fatalf("truncated csv is not valid CSV: %v", err)
				}
				if !strings.Contains(stderr.String(), "byte_limit") {
					t.Fatalf("expected byte_limit notice on stderr for csv, got %q", stderr.String())
				}
			case "tsv":
				if !strings.Contains(stderr.String(), "byte_limit") {
					t.Fatalf("expected byte_limit notice on stderr for tsv, got %q", stderr.String())
				}
			}
		})
	}

	// Verify --views formats cleanly in json, table, csv, tsv.
	views := []postgres.ViewInfo{
		{
			Name: "tasks_v",
			Columns: []postgres.ViewColumn{
				{Name: "id", DataType: "text", Nullable: false},
				{Name: "status", DataType: "text", Nullable: false},
			},
		},
	}
	for _, format := range []string{"json", "table", "csv", "tsv"} {
		fake := &fakeQueryExecutor{views: views}
		var stdout bytes.Buffer
		env := queryEnv{
			Ctx:    context.Background(),
			Stdout: &stdout,
			Open:   func(context.Context) (queryExecutor, func(), error) { return fake, nil, nil },
		}
		if err := queryCmd(env, []string{"--views", "--format", format}); err != nil {
			t.Fatalf("--views (%s): %v", format, err)
		}
		if !strings.Contains(stdout.String(), "tasks_v") {
			t.Fatalf("--views (%s) missing tasks_v:\n%s", format, stdout.String())
		}
	}
}

// TestQueryCmdLivePostgres exercises `quartermaster query` end-to-end through
// openReadOnlyQueryRunner, qm_readonly, qm_views.*, psql service=qm-readonly,
// and storeRestoreVerify on a single shared ephemeral PostgreSQL cluster.
func TestQueryCmdLivePostgres(t *testing.T) {
	bins := requireLocalPostgres(t)
	root, err := trackedShortTempDir("qmq", storeDefaultPort)
	if err != nil {
		t.Fatalf("mkShortTempDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	// Arrange XDG dirs so openReadOnlyQueryRunner resolves our ephemeral cluster
	// without any DSN/socket flags.
	qmCfgRoot := filepath.Join(root, "cfg")
	rtRoot := filepath.Join(root, "rt")
	stateDir := filepath.Join(root, "st")
	for _, d := range []string{qmCfgRoot, rtRoot, stateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", qmCfgRoot)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	t.Setenv("XDG_RUNTIME_DIR", rtRoot)
	// Inject hostile ambient PG* env vars to verify quartermaster query ignores them.
	t.Setenv("PGHOST", "/nonexistent/foreign-pg")
	t.Setenv("PGPORT", "65432")
	t.Setenv("PGUSER", "postgres")
	t.Setenv("PGDATABASE", "foreign_db")
	t.Setenv("PGOPTIONS", "-c fsync=off")

	flags := storePathFlags{
		dataDir:   filepath.Join(root, "d"),
		configDir: filepath.Join(qmCfgRoot, "pg"),
		backupDir: filepath.Join(root, "b"),
		socketDir: filepath.Join(rtRoot, "qm-pg"),
		database:  storeDefaultDatabase,
		port:      storeDefaultPort,
	}
	paths, err := resolveStorePathsOn(defaultPlatform, flags, bins.Major)
	if err != nil {
		t.Fatalf("resolveStorePathsOn: %v", err)
	}

	sEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(sEnv, flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}

	fx := &ephemeralPGFixture{
		root:      root,
		flags:     flags,
		paths:     paths,
		bins:      bins,
		stateDir:  stateDir,
		configDir: flags.configDir,
		logFile:   filepath.Join(root, "pg.log"),
	}
	fx.startPG(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Run embedded migrations (including 0005_views.sql) and seed test data.
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	defer adminDB.Close()

	if _, err := adminDB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-query-e2e"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}

	appDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   postgres.RoleApp,
		ExpectedInstallationID: initRes.InstallationID,
	})
	if err != nil {
		t.Fatalf("open app db: %v", err)
	}
	defer appDB.Close()

	authDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   postgres.RoleAuthority,
		ExpectedInstallationID: initRes.InstallationID,
	})
	if err != nil {
		t.Fatalf("open authority db: %v", err)
	}
	defer authDB.Close()

	const (
		noteSecret    = "ghp_liveclitest1234567890"
		eventSecret   = "live_event_secret_999"
		tapNonce      = "live_tap_nonce_999"
		challengeSec  = "live_challenge_nonce_999"
		ephemTitleSec = "live_ephemeral_hidden_999"
	)

	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status, ephemeral) VALUES
			('qm-cli-1', 'CLI telemetry task', 'open', false),
			('qm-cli-ephem', $1, 'open', true)
	`, ephemTitleSec); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.task_notes (task_id, seq, actor, body)
		VALUES ('qm-cli-1', 1, 'worker-1', $1)
	`, "pushed with token "+noteSecret+" and https://example.com/cb?sig=abc"); err != nil {
		t.Fatalf("seed task_notes: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.friction_reports (category, summary, task_id, role, source, fingerprint)
		VALUES
			('tooling', 'slow vet run', 'qm-cli-1', 'implementer', 'cli', 'fr-aaaaaaaaaaaa'),
			('tooling', 'slow vet run', 'qm-cli-1', 'implementer', 'cli', 'fr-aaaaaaaaaaaa')
	`); err != nil {
		t.Fatalf("seed friction_reports: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.events (lineage, epoch, kind, task_id, actor, payload)
		VALUES ('lin-query-e2e', 'ep-1', 'task.updated', 'qm-cli-1', 'worker-1', $1::jsonb)
	`, `{"secret":"`+eventSecret+`"}`); err != nil {
		t.Fatalf("seed events: %v", err)
	}
	if _, err := appDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tap_used_nonces (nonce, expires_at) VALUES ($1, now() + interval '1 hour')
	`, tapNonce); err != nil {
		t.Fatalf("seed tap_used_nonces: %v", err)
	}
	if _, err := authDB.Pool().Exec(ctx, `
		INSERT INTO qm_auth.installations (installation_id, history_lineage, epoch, mode, fence_term, commit_pos, state_root)
		VALUES ($1, 'lin-query-e2e', 1, 'local_store', 1, 1, 'root-1')
	`, initRes.InstallationID); err != nil {
		t.Fatalf("seed installation: %v", err)
	}
	if _, err := authDB.Pool().Exec(ctx, `
		INSERT INTO qm_auth.commits (installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at)
		VALUES ($1, 1, 1, 'root-0', 'root-1', 'init', now())
	`, initRes.InstallationID); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	if _, err := authDB.Pool().Exec(ctx, `
		INSERT INTO qm_auth.challenges (challenge_id, scope, nonce, channel_mechanism, operator_channel_id, issued_at, expires_at, installation_id, history_lineage, task_id, task_incarnation)
		VALUES ('ch-1', 'human_choice', $2, 'tap', 'chan', now(), now() + interval '10m', $1, 'lin-query-e2e', 'qm-cli-1', 1)
	`, initRes.InstallationID, challengeSec); err != nil {
		t.Fatalf("seed challenges: %v", err)
	}

	runCLI := func(args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		err := queryCmd(liveQueryEnv(commandEnv{
			Stdin:  strings.NewReader(""),
			Stdout: &stdout,
			Stderr: &stderr,
			Getenv: os.Getenv,
		}), args)
		return stdout.String(), stderr.String(), err
	}

	// 1. --views --json lists all 14 curated views.
	out, _, err := runCLI("--views", "--json")
	if err != nil {
		t.Fatalf("query --views --json: %v", err)
	}
	var viewsPayload struct {
		Views []postgres.ViewInfo `json:"views"`
	}
	if err := json.Unmarshal([]byte(out), &viewsPayload); err != nil {
		t.Fatalf("unmarshal --views: %v", err)
	}
	if len(viewsPayload.Views) != len(postgres.CuratedViews) {
		t.Fatalf("got %d views, want %d", len(viewsPayload.Views), len(postgres.CuratedViews))
	}

	// 2. RFC Section 5.3 friction aggregation query with --format json.
	out, _, err = runCLI(
		`SELECT category, fingerprint, count(*) AS n, min(summary)
		 FROM friction_v WHERE at >= now() - interval '14 days'
		 GROUP BY 1, 2 ORDER BY n DESC LIMIT 10`,
		"--format", "json",
	)
	if err != nil {
		t.Fatalf("RFC friction query failed: %v", err)
	}
	var frRes postgres.QueryResult
	if err := json.Unmarshal([]byte(out), &frRes); err != nil {
		t.Fatalf("unmarshal friction query: %v", err)
	}
	if frRes.RowCount != 1 || frRes.Rows[0][0] != "tooling" || frRes.Rows[0][1] != "fr-aaaaaaaaaaaa" || frRes.Rows[0][2] != float64(2) {
		t.Fatalf("unexpected friction query result: %+v", frRes)
	}

	// 3. Redacted notes, hidden ephemeral tasks, zero event payload/nonces.
	for _, sql := range []string{
		`SELECT * FROM tasks_v`,
		`SELECT * FROM task_notes_v`,
		`SELECT * FROM events_v`,
		`SELECT * FROM authority_summary_v`,
	} {
		qOut, _, qErr := runCLI(sql, "--format", "json")
		if qErr != nil {
			t.Fatalf("query %q failed: %v", sql, qErr)
		}
		for _, secret := range []string{noteSecret, eventSecret, tapNonce, challengeSec, ephemTitleSec, "sig=abc"} {
			if strings.Contains(qOut, secret) {
				t.Fatalf("query %q leaked secret %q:\n%s", sql, secret, qOut)
			}
		}
	}

	// 4. Default row limit (200) and 256 KiB byte cap enforced end-to-end.
	out, _, err = runCLI(`SELECT g FROM generate_series(1, 300) AS g`, "--format", "json")
	if err != nil {
		t.Fatalf("default limit query failed: %v", err)
	}
	var limRes postgres.QueryResult
	if err := json.Unmarshal([]byte(out), &limRes); err != nil {
		t.Fatalf("unmarshal limit query: %v", err)
	}
	if limRes.RowCount != 200 || !limRes.Truncated || limRes.TruncatedReason != postgres.QueryTruncatedRowLimit {
		t.Fatalf("unexpected limit result: %+v", limRes)
	}

	for _, fmtName := range []string{"json", "table", "csv"} {
		bOut, _, bErr := runCLI(`SELECT g, repeat('x', 4000) AS pad FROM generate_series(1, 200) AS g`, "--format", fmtName)
		if bErr != nil {
			t.Fatalf("byte cap query (%s) failed: %v", fmtName, bErr)
		}
		if len(bOut) > postgres.DefaultQueryMaxBytes {
			t.Fatalf("byte cap query (%s) emitted %d bytes > %d", fmtName, len(bOut), postgres.DefaultQueryMaxBytes)
		}
	}

	// 5. Negative security & timeout checks via CLI.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"base core table", []string{"SELECT * FROM qm_core.tasks"}},
		{"base auth table", []string{"SELECT * FROM qm_auth.challenges"}},
		{"tap nonces table", []string{"SELECT * FROM qm_core.tap_used_nonces"}},
		{"delete view", []string{"DELETE FROM tasks_v"}},
		{"multi statement", []string{"SELECT 1; SELECT 2"}},
		{"statement timeout", []string{"SELECT pg_sleep(2)", "--timeout", "200ms"}},
	} {
		if _, _, err := runCLI(tc.args...); err == nil {
			t.Errorf("CLI query unexpectedly succeeded for %s (%v)", tc.name, tc.args)
		}
	}

	// 6. Direct psql "service=qm-readonly" (RFC Section 5.3 layer 4) obeys the
	// exact same qm_readonly constraints.
	psqlOut, psqlErr, err := runPGCmdSplit(ctx, []string{"PGSERVICEFILE=" + paths.PGServiceConf()}, "",
		bins.PSQL, "service=qm-readonly", "-X", "-At", "-v", "ON_ERROR_STOP=1",
		"-c", "SELECT count(*) FROM tasks_v")
	if err != nil {
		t.Fatalf("psql service=qm-readonly SELECT tasks_v failed: %v\nstderr: %s", err, psqlErr)
	}
	if strings.TrimSpace(psqlOut) != "1" {
		t.Fatalf("psql service=qm-readonly tasks_v count = %q, want 1", strings.TrimSpace(psqlOut))
	}
	if _, _, err := runPGCmdSplit(ctx, []string{"PGSERVICEFILE=" + paths.PGServiceConf()}, "",
		bins.PSQL, "service=qm-readonly", "-X", "-v", "ON_ERROR_STOP=1",
		"-c", "SELECT * FROM qm_core.tasks"); err == nil {
		t.Fatalf("psql service=qm-readonly unexpectedly read qm_core.tasks")
	}

	// 7. Backup + restore-verify validates all 14 views execute cleanly under qm_readonly.
	bakRes, err := storeBackup(sEnv, flags, "views-check", postgres.RoleBackup, true)
	if err != nil {
		t.Fatalf("storeBackup: %v", err)
	}
	rvRes, err := storeRestoreVerify(sEnv, flags, bakRes.Archive, false, true)
	if err != nil || !rvRes.OK {
		t.Fatalf("storeRestoreVerify failed: err=%v res=%+v", err, rvRes)
	}
	foundViewsCheck := false
	for _, c := range rvRes.Checks {
		if c.Name == "qm_views_readonly" && c.OK && strings.Contains(c.Detail, "14 view(s)") {
			foundViewsCheck = true
		}
	}
	if !foundViewsCheck {
		t.Fatalf("storeRestoreVerify missing passing 14-view qm_views_readonly check: %+v", rvRes.Checks)
	}
}

func TestQueryCmdFailsClosedOnRetiredStoreBackend(t *testing.T) {
	cfgDir := t.TempDir()
	for _, retired := range []string{storeBackendLegacy, "dolt", "mysql", "beads"} {
		t.Run(retired, func(t *testing.T) {
			envMap := map[string]string{
				"QUARTERMASTER_CONFIG_DIR": cfgDir,
				storeBackendEnv:            retired,
			}
			var out, errBuf bytes.Buffer
			err := queryCmd(queryEnv{
				Ctx:    context.Background(),
				Getenv: func(k string) string { return envMap[k] },
				Stdout: &out,
				Stderr: &errBuf,
			}, []string{"SELECT 1"})
			if !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("queryCmd(%q) err = %v, want retired ErrInvalidInput", retired, err)
			}
		})
	}
}
