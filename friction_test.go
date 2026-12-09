package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFrictionSecretScrubbing(t *testing.T) {
	stateRoot := t.TempDir()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	secrets := []string{
		"ghp" + "_1234567890abcdef123456",
		"github_pat" + "_11AABBCCDD_secretvalue999",
		"AKIA" + "IOSFODNN7EXAMPLE",
		"xoxb" + "-1234567890-abcdef123456",
		"xoxe" + "-1-aabbccddeeff112233",
		"sk" + "-proj-secretkeyvalue1234567890",
		"sk" + "-ant-api03-secretvalue12345678",
		"sk_live" + "_secretstripe1234567890",
		"AIza" + "SyD-ExampleKey12345678901234567890",
		"ya29" + ".a0ARrdaM-example-oauth-token-1234567890",
		"eyJ" + "hbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturepart1234567890",
		"supersecretpassword",
		"tok_secret_value_12345",
		"cookie_sid_secret_999",
		"curlsecretpass",
		"querysecretvalue",
		"tapTokenPart123456.signatureHexPart1234567890abcdef1234567890",
		"MIIEpAIBAAKCAQEAsecretkeydata",
		"100.64.10.20:8443",
		"workstation.tail9999.ts.net",
	}

	detail := strings.Join([]string{
		"Authorization: Bearer " + secrets[10],
		"Authorization: Token " + secrets[12],
		"Cookie: session=abc; sid=" + secrets[13],
		"GITHUB_TOKEN=" + secrets[0],
		"export AWS_SECRET_ACCESS_KEY=" + secrets[2],
		"curl -u admin:" + secrets[14] + " https://user:" + secrets[11] + "@api.example.com/v1?api_key=" + secrets[15],
		"https://" + secrets[1] + "@github.com/org/repo.git",
		"tap=http://" + secrets[18] + "/tap/" + secrets[16],
		"inbox=http://" + secrets[19] + "/inbox",
		"slack=" + secrets[3] + " " + secrets[4],
		"keys=" + secrets[5] + " " + secrets[6] + " " + secrets[7] + " " + secrets[8] + " " + secrets[9],
		"-----BEGIN " + "OPENSSH PRIVATE KEY-----\n" + secrets[17] + "\n-----END " + "OPENSSH PRIVATE KEY-----",
		"\x1b[31merror: cache lock failed\x1b[0m",
	}, "\n")

	rec, redacted, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "env",
		Summary:  "Auth failure with token " + secrets[0] + " during test setup",
		Detail:   detail,
		Tool:     "curl --token " + secrets[12],
		Bead:     "task-101",
		Role:     "implementer",
		Source:   "cli",
		At:       now,
	})
	if err != nil {
		t.Fatalf("recordFrictionInDir failed: %v", err)
	}
	if !redacted {
		t.Fatal("expected redacted=true when secrets were supplied")
	}

	rawDisk, err := os.ReadFile(frictionPathInDir(stateRoot))
	if err != nil {
		t.Fatalf("read friction.jsonl: %v", err)
	}
	diskStr := string(rawDisk)
	for _, secret := range secrets {
		if strings.Contains(diskStr, secret) {
			t.Fatalf("secret %q leaked into friction.jsonl: %s", secret, diskStr)
		}
		if strings.Contains(rec.Summary, secret) || strings.Contains(rec.Detail, secret) || strings.Contains(rec.Tool, secret) {
			t.Fatalf("secret %q leaked into returned record: %+v", secret, rec)
		}
	}
	if strings.Contains(diskStr, "\x1b") {
		t.Fatalf("ANSI escape leaked into friction.jsonl: %q", diskStr)
	}
	if !strings.Contains(rec.Summary, "during test setup") {
		t.Fatalf("expected non-secret summary context preserved, got %q", rec.Summary)
	}

	// Secret located past truncation boundary must still be redacted before truncation.
	longPrefix := strings.Repeat("word ", 70)
	longRec, longRedacted, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "tooling",
		Summary:  longPrefix + "GITHUB_TOKEN=" + "ghp" + "_boundarysecret99999999",
		Detail:   strings.Repeat("ctx ", 200) + "Authorization: Bearer " + "sk" + "-proj-boundarysecret999999",
		Source:   "cli",
		At:       now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("long friction write failed: %v", err)
	}
	if !longRedacted {
		t.Fatal("expected longRedacted=true for secret after truncation boundary")
	}
	if utf8.RuneCountInString(longRec.Summary) > frictionMaxSummaryRunes+1 {
		t.Fatalf("summary exceeded max runes: %d", utf8.RuneCountInString(longRec.Summary))
	}
	if utf8.RuneCountInString(longRec.Detail) > frictionMaxDetailRunes+1 {
		t.Fatalf("detail exceeded max runes: %d", utf8.RuneCountInString(longRec.Detail))
	}
	rawDisk2, err := os.ReadFile(frictionPathInDir(stateRoot))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDisk2), "boundarysecret") {
		t.Fatalf("boundary secret leaked into friction.jsonl: %s", string(rawDisk2))
	}

	// Pure-secret summary must be rejected and never written.
	beforeLen := len(rawDisk2)
	_, _, err = recordFrictionInDir(stateRoot, FrictionInput{
		Category: "env",
		Summary:  "ghp" + "_1234567890abcdef123456",
		Source:   "cli",
		At:       now.Add(2 * time.Minute),
	})
	var verr *frictionValidationError
	if !errors.As(err, &verr) || verr.Field != "summary" {
		t.Fatalf("pure-secret summary err = %v, want summary validation error", err)
	}
	afterDisk, err := os.ReadFile(frictionPathInDir(stateRoot))
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDisk) != beforeLen {
		t.Fatalf("pure-secret rejection wrote bytes: before=%d after=%d", beforeLen, len(afterDisk))
	}

	// Pure-secret detail/tool are stripped to empty string while keeping non-secret summary.
	cleanRec, wasRedacted, err := recordFrictionInDir(stateRoot, FrictionInput{
		Category: "ci",
		Summary:  "CI runner cache miss",
		Detail:   "ghp" + "_onlysecret1234567890",
		Tool:     "AKIA" + "IOSFODNN7EXAMPLE",
		Source:   "cli",
		At:       now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("record with pure-secret detail failed: %v", err)
	}
	if !wasRedacted || cleanRec.Detail != "" || cleanRec.Tool != "" {
		t.Fatalf("expected pure-secret detail/tool cleared, got redacted=%v rec=%+v", wasRedacted, cleanRec)
	}
}

func TestFrictionFilePermissionsAndConcurrentAppend(t *testing.T) {
	stateRoot := t.TempDir()
	path := frictionPathInDir(stateRoot)

	// Pre-create with looser permissions to verify append tightens to 0600.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const perWorker = 10
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				_, _, err := recordFrictionInDir(stateRoot, FrictionInput{
					Category: "harness",
					Summary:  fmt.Sprintf("concurrent lock contention %d-%d", workerID, i),
					Detail:   fmt.Sprintf("worker %d iteration %d", workerID, i),
					Tool:     "go",
					Bead:     fmt.Sprintf("task-%d", workerID),
					Role:     "implementer",
					Source:   "cli",
					At:       base.Add(time.Duration(workerID*100+i) * time.Millisecond),
				})
				if err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent recordFrictionInDir error: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat friction.jsonl: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("friction.jsonl perm = %#o, want 0600", perm)
	}

	recs, err := readFrictionFromDir(stateRoot, time.Time{})
	if err != nil {
		t.Fatalf("readFrictionFromDir: %v", err)
	}
	if len(recs) != workers*perWorker {
		t.Fatalf("read %d records, want %d", len(recs), workers*perWorker)
	}
}

func TestFrictionReadMalformedLineResilience(t *testing.T) {
	stateRoot := t.TempDir()
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	since := now.Add(-24 * time.Hour)

	valid1, _ := json.Marshal(FrictionRecord{
		Version:     frictionSchemaVersion,
		At:          now.Add(-2 * time.Hour),
		Category:    "env",
		Summary:     "first valid entry",
		Fingerprint: "fr-111111111111",
	})
	oldRec, _ := json.Marshal(FrictionRecord{
		Version:     frictionSchemaVersion,
		At:          now.Add(-48 * time.Hour),
		Category:    "env",
		Summary:     "too old entry",
		Fingerprint: "fr-222222222222",
	})
	valid2, _ := json.Marshal(FrictionRecord{
		Version:     frictionSchemaVersion,
		At:          now.Add(-1 * time.Hour),
		Category:    "tooling",
		Summary:     "second valid entry",
		Fingerprint: "fr-333333333333",
	})
	oversized := `{"v":1,"at":"2026-12-09T14:30:00Z","category":"env","summary":"` + strings.Repeat("x", frictionMaxLineBytes+64) + `"}`

	content := strings.Join([]string{
		"",
		"{broken json",
		string(oldRec),
		string(valid1),
		`{"v":1,"category":"env","summary":"missing timestamp"}`,
		oversized,
		"not json at all",
		string(valid2),
		"",
	}, "\n")
	if err := os.WriteFile(frictionPathInDir(stateRoot), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	recs, err := readFrictionFromDir(stateRoot, since)
	if err != nil {
		t.Fatalf("readFrictionFromDir failed: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d valid records, want 2: %+v", len(recs), recs)
	}
	if recs[0].Summary != "first valid entry" || recs[1].Summary != "second valid entry" {
		t.Fatalf("unexpected records: %+v", recs)
	}
}

func TestFrictionCLIReportAndList(t *testing.T) {
	stateRoot := t.TempDir()
	now := time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)

	envMap := map[string]string{
		"QUARTERMASTER_BEAD": "task-201",
		"QUARTERMASTER_ROLE": "investigator",
	}
	getenv := func(k string) string { return envMap[k] }

	// 1. Report via --summary + --category + --detail + --tool + --json, inheriting bead/role from env.
	var out bytes.Buffer
	err := frictionCmd(frictionCmdEnv{
		StateDir: stateRoot,
		Stdout:   &out,
		Getenv:   getenv,
		Now:      func() time.Time { return now },
	}, []string{
		"--category", "tooling",
		"--summary", "go test cache permission denied on task-201",
		"--detail", "chmod failed while writing build cache",
		"--tool", "go",
		"--json",
	})
	if err != nil {
		t.Fatalf("frictionCmd report --json failed: %v", err)
	}
	var rec1 FrictionRecord
	if err := json.Unmarshal(out.Bytes(), &rec1); err != nil {
		t.Fatalf("unmarshal report json: %v\nbody=%s", err, out.String())
	}
	if rec1.Category != "tooling" || rec1.Bead != "task-201" || rec1.Role != "investigator" || rec1.Tool != "go" || rec1.Source != "cli" {
		t.Fatalf("unexpected record 1: %+v", rec1)
	}
	if !strings.HasPrefix(rec1.Fingerprint, "fr-") {
		t.Fatalf("expected fr- fingerprint, got %q", rec1.Fingerprint)
	}

	// 2. Report via positional summary, --command alias, explicit bead/role, same normalized pattern -> identical fingerprint!
	out.Reset()
	err = frictionCmd(frictionCmdEnv{
		StateDir: stateRoot,
		Stdout:   &out,
		Getenv:   func(string) string { return "" },
		Now:      func() time.Time { return now.Add(5 * time.Minute) },
	}, []string{
		"report",
		"--category", "tooling",
		"--command", "go",
		"--bead", "task-202",
		"--role", "implementer",
		"go", "test", "cache", "permission", "denied", "on", "task-202",
	})
	if err != nil {
		t.Fatalf("frictionCmd positional report failed: %v", err)
	}
	if !strings.Contains(out.String(), "recorded friction [tooling] "+rec1.Fingerprint) {
		t.Fatalf("expected matching fingerprint %s in output, got %q", rec1.Fingerprint, out.String())
	}

	// 3. Default category ("other") and coordinator env inference.
	out.Reset()
	err = frictionCmd(frictionCmdEnv{
		StateDir: stateRoot,
		Stdout:   &out,
		Getenv: func(k string) string {
			if k == layerEnv {
				return layerExec
			}
			return ""
		},
		Now: func() time.Time { return now.Add(10 * time.Minute) },
	}, []string{"--json", "flaky local docker socket timeout"})
	if err != nil {
		t.Fatalf("frictionCmd default category failed: %v", err)
	}
	var rec3 FrictionRecord
	if err := json.Unmarshal(out.Bytes(), &rec3); err != nil {
		t.Fatal(err)
	}
	if rec3.Category != "other" || rec3.Role != "coordinator" || rec3.Bead != "" {
		t.Fatalf("unexpected record 3: %+v", rec3)
	}

	// 4. List with filters (--category, --json, and plain table output).
	out.Reset()
	err = frictionCmd(frictionCmdEnv{
		StateDir: stateRoot,
		Stdout:   &out,
		Now:      func() time.Time { return now.Add(15 * time.Minute) },
	}, []string{"list", "--category", "tooling", "--json"})
	if err != nil {
		t.Fatalf("friction list --json failed: %v", err)
	}
	var listed []FrictionRecord
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("unmarshal list json: %v", err)
	}
	if len(listed) != 2 || listed[0].Bead != "task-201" || listed[1].Bead != "task-202" {
		t.Fatalf("unexpected filtered list: %+v", listed)
	}

	out.Reset()
	err = frictionCmd(frictionCmdEnv{
		StateDir: stateRoot,
		Stdout:   &out,
		Now:      func() time.Time { return now.Add(15 * time.Minute) },
	}, []string{"list", "--limit", "1"})
	if err != nil {
		t.Fatalf("friction list table failed: %v", err)
	}
	if !strings.Contains(out.String(), "flaky local docker socket timeout") || strings.Contains(out.String(), "task-201") {
		t.Fatalf("unexpected limited table output:\n%s", out.String())
	}

	// 5. Validation failures.
	badInvocations := [][]string{
		{},
		{"--category", "bogus", "something"},
		{"--summary", "one", "two"},
		{"--tool", "go", "--command", "git", "conflict"},
		{"--bead", "bad bead!", "summary"},
		{"--role", "BAD_ROLE", "summary"},
		{"--role", "bad role!", "summary"},
		{"list", "extra-pos"},
		{"list", "--limit", "-1"},
	}
	for _, args := range badInvocations {
		if err := frictionCmd(frictionCmdEnv{StateDir: stateRoot, Stdout: &out}, args); err == nil {
			t.Errorf("frictionCmd(%q) succeeded, want error", args)
		}
	}
}

func TestFrictionRegisteredCommandAndRepoLessRun(t *testing.T) {
	// Works via top-level run() even without a repo configured in config.toml.
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	stateDirPath := filepath.Join(dir, "state")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDirPath)
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, "")
	t.Setenv("QUARTERMASTER_BEAD", "")
	t.Setenv("QUARTERMASTER_ROLE", "")

	out := captureStdout(t, func() {
		if err := run([]string{"friction", "--category", "docs", "--summary", "quickstart missing env flag", "--json"}); err != nil {
			t.Fatalf("run(friction) without repo failed: %v", err)
		}
	})
	var rec FrictionRecord
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("unmarshal stdout: %v (out=%q)", err, out)
	}
	if rec.Category != "docs" || rec.Summary != "quickstart missing env flag" {
		t.Fatalf("unexpected record from run(): %+v", rec)
	}

	// Help text includes the registered friction command.
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster friction ")
	}) {
		t.Fatalf("friction not registered in help: %v", registeredCommands())
	}

	// Layer-2 operator fence still blocks --by operator on friction.
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"friction", "--by", "human", "test"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("expected Layer-2 operator fence error, got %v", err)
	}
}
