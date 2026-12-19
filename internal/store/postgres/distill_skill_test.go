package postgres

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// distillSkillPath is the baked distill skill, relative to this package.
const distillSkillPath = "../../../skills/distill/SKILL.md"

var distillSkillQueryLine = regexp.MustCompile(`^\s*quartermaster query "([^"]+)"`)

// distillSkillQueries returns the SQL of every `quartermaster query "<sql>"`
// command the distill skill tells an agent to run.
func distillSkillQueries(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(distillSkillPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := distillSkillQueryLine.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	if len(out) == 0 {
		t.Fatalf("no quartermaster query commands found in %s", distillSkillPath)
	}
	return out
}

func distillSkillQuery(t *testing.T, queries []string, marker string) string {
	t.Helper()
	var found []string
	for _, q := range queries {
		if strings.Contains(q, marker) {
			found = append(found, q)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one distill skill query containing %q, got %d", marker, len(found))
	}
	return found[0]
}

// TestDistillSkillQueries runs every query in the distill skill as the
// read-only role, and checks the two windows the skill's judgement relies
// on: a task's refusals count as a loop only when three land within 15
// minutes, and verifier failures are windowed by when they were recorded,
// not by when their task changed.
func TestDistillSkillQueries(t *testing.T) {
	queries := distillSkillQueries(t)
	burstSQL := distillSkillQuery(t, queries, "lag(at, 2)")
	verifySQL := distillSkillQuery(t, queries, "VERIFY: fail")

	pg := startEphemeralPG(t, pgClusterOpts{})
	adminDB := pg.migrateAndSeedIdentity(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	roDB, err := OpenReadOnly(ctx, Config{
		SocketDir:              pg.socketDir,
		Port:                   pg.port,
		Database:               pg.database,
		ExpectedInstallationID: pg.installationID,
	})
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	t.Cleanup(roDB.Close)
	runner, err := NewQueryRunner(roDB)
	if err != nil {
		t.Fatalf("NewQueryRunner failed: %v", err)
	}

	if _, err := adminDB.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status, priority) VALUES
			('qm-burst', 'refused three times in nine minutes', 'open', 2),
			('qm-spread', 'refused once per wake over a day', 'open', 2),
			('qm-mixed', 'refused at different classes', 'open', 2),
			('qm-stale', 'refused in a burst last month', 'open', 2),
			('qm-old-fail', 'failed verification weeks ago, touched today', 'open', 2),
			('qm-new-fail', 'failed verification today', 'open', 2);

		INSERT INTO qm_core.journal_entries (at, kind, task_id, class, action, pass, text) VALUES
			-- A loop: the same action and class refused three times in nine minutes.
			(now() - interval '3 hours',                         'check', 'qm-burst', 4, 'merge', false, 'refused'),
			(now() - interval '3 hours' + interval '4 minutes',  'check', 'qm-burst', 4, 'merge', false, 'refused'),
			(now() - interval '3 hours' + interval '9 minutes',  'check', 'qm-burst', 4, 'merge', false, 'refused'),
			-- Passing checks never count.
			(now() - interval '2 hours',                         'check', 'qm-burst', 2, 'push', true, 'ok'),
			(now() - interval '2 hours' + interval '1 minute',   'check', 'qm-burst', 2, 'push', true, 'ok'),
			(now() - interval '2 hours' + interval '2 minutes',  'check', 'qm-burst', 2, 'push', true, 'ok'),
			-- A breaker pausing work as designed: one refusal per wake, hours apart.
			(now() - interval '30 hours', 'check', 'qm-spread', 8, 'approve', false, 'refused'),
			(now() - interval '25 hours', 'check', 'qm-spread', 8, 'approve', false, 'refused'),
			(now() - interval '20 hours', 'check', 'qm-spread', 8, 'approve', false, 'refused'),
			(now() - interval '15 hours', 'check', 'qm-spread', 8, 'approve', false, 'refused'),
			(now() - interval '11 hours', 'check', 'qm-spread', 8, 'approve', false, 'refused'),
			-- Three refusals in two minutes, but not for the same class.
			(now() - interval '1 hour',                         'check', 'qm-mixed', 8, 'approve', false, 'refused'),
			(now() - interval '1 hour' + interval '1 minute',   'check', 'qm-mixed', 7, 'approve', false, 'refused'),
			(now() - interval '1 hour' + interval '2 minutes',  'check', 'qm-mixed', 8, 'approve', false, 'refused'),
			-- A burst before the window.
			(now() - interval '30 days',                        'check', 'qm-stale', 7, 'apply', false, 'refused'),
			(now() - interval '30 days' + interval '1 minute',  'check', 'qm-stale', 7, 'apply', false, 'refused'),
			(now() - interval '30 days' + interval '2 minutes', 'check', 'qm-stale', 7, 'apply', false, 'refused');

		INSERT INTO qm_core.task_notes (task_id, seq, actor, body, created_at) VALUES
			('qm-old-fail', 1, 'verifier', 'VERIFY: fail - criterion 1 not met', now() - interval '20 days'),
			('qm-old-fail', 2, 'worker', 'closing after a manual fix', now()),
			('qm-new-fail', 1, 'verifier', 'VERIFY: fail - criterion 2 not met', now() - interval '1 hour');
	`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	for _, q := range queries {
		if _, err := runner.Query(ctx, q, QueryOptions{Limit: MaxQueryRowLimit}); err != nil {
			t.Errorf("distill skill query does not run as %s: %v\n%s", RoleReadOnly, err, q)
		}
	}

	burst, err := runner.Query(ctx, burstSQL, QueryOptions{})
	if err != nil {
		t.Fatalf("burst query: %v", err)
	}
	var loops []string
	for _, row := range burst.Rows {
		loops = append(loops, fmt.Sprintf("%v/%v/%v x%v", row[0], row[1], row[2], row[3]))
	}
	if want := []string{"qm-burst/merge/4 x1"}; !slices.Equal(loops, want) {
		t.Errorf("refusal bursts = %v, want %v (columns %v)", loops, want, burst.Columns)
	}

	verify, err := runner.Query(ctx, verifySQL, QueryOptions{})
	if err != nil {
		t.Fatalf("verify query: %v", err)
	}
	var failed []string
	for _, row := range verify.Rows {
		failed = append(failed, fmt.Sprint(row[0]))
	}
	if want := []string{"qm-new-fail"}; !slices.Equal(failed, want) {
		t.Errorf("verifier failures in the window = %v, want %v", failed, want)
	}
}
