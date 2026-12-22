package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

const (
	defaultLivePGHost   = "/run/user/1000/qm-pg"
	defaultLivePGDB     = "quartermaster"
	plansFixturePath    = "crates/qm-compat/tests/fixtures/plans.json"
	compatCasesFilePath = "crates/qm-compat/tests/fixtures/compat_cases.json"
)

type digestPlanFixture struct {
	TaskID string          `json:"task_id"`
	Digest string          `json:"digest"`
	Plan   json.RawMessage `json:"plan"`
}

type compatCaseFixture struct {
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	OldView   string          `json:"old_view"`
	Canonical string          `json:"canonical,omitempty"`
	SHA256    string          `json:"sha256"`
}

// decodePlanOnly mirrors parsePlan's strict decode without validation or
// preview-file reads so stored plans can be re-digested without side effects.
func decodePlanOnly(data []byte) (Plan, error) {
	var p Plan
	norm, err := compatjson.Normalize(data, &p)
	if err != nil {
		return p, err
	}
	dec := json.NewDecoder(bytes.NewReader(norm))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, err
	}
	return p, nil
}

func writeFixtureJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func TestGenFixtures(t *testing.T) {
	if os.Getenv("QM_GEN_FIXTURES") != "1" {
		t.Skip("set QM_GEN_FIXTURES=1 to regenerate Rust Phase 0 fixtures")
	}

	t.Run("Plans", generatePlanFixtures)
	t.Run("Compat", generateCompatCaseFixtures)
}

func generatePlanFixtures(t *testing.T) {
	pgHost := os.Getenv("PGHOST")
	if pgHost == "" {
		pgHost = defaultLivePGHost
	}

	const query = `SELECT COALESCE(
  json_agg(
    json_build_object(
      'task_id', COALESCE(task_id, ''),
      'digest', digest,
      'plan', plan_json
    )
    ORDER BY task_id ASC, digest ASC
  ),
  '[]'::json
) FROM qm_core.execution_plans;`

	cmd := exec.Command("psql", "-X", "-A", "-t", "-q", "-d", defaultLivePGDB, "-c", query)
	cmd.Env = append(os.Environ(),
		"PGHOST="+pgHost,
		"PGOPTIONS=-c default_transaction_read_only=on",
	)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("psql query failed: %v\nstderr: %s", err, string(ee.Stderr))
		}
		t.Fatalf("psql query failed: %v", err)
	}

	var rows []digestPlanFixture
	if err := json.Unmarshal(bytes.TrimSpace(out), &rows); err != nil {
		t.Fatalf("decode psql output: %v", err)
	}
	if len(rows) == 0 {
		t.Fatalf("no rows returned from qm_core.execution_plans")
	}

	slices.SortFunc(rows, func(a, b digestPlanFixture) int {
		if c := strings.Compare(a.TaskID, b.TaskID); c != 0 {
			return c
		}
		return strings.Compare(a.Digest, b.Digest)
	})

	matched := 0
	for i := range rows {
		r := &rows[i]
		p, err := decodePlanOnly(r.Plan)
		if err != nil {
			t.Errorf("task_id=%q digest=%s: decode plan_json: %v", r.TaskID, r.Digest, err)
			continue
		}
		got, err := p.digest()
		if err != nil {
			t.Errorf("task_id=%q digest=%s: recompute digest: %v", r.TaskID, r.Digest, err)
			continue
		}
		if got != r.Digest {
			t.Errorf("task_id=%q: digest mismatch: stored=%s recomputed=%s", r.TaskID, r.Digest, got)
			continue
		}
		matched++
	}

	if matched != len(rows) {
		t.Fatalf("plan digest verification failed: %d/%d matched", matched, len(rows))
	}

	if err := writeFixtureJSON(plansFixturePath, rows); err != nil {
		t.Fatalf("write %s: %v", plansFixturePath, err)
	}
	t.Logf("wrote %s (%d/%d recomputed digests matched)", plansFixturePath, matched, len(rows))
}

func generateCompatCaseFixtures(t *testing.T) {
	type caseSpec struct {
		name   string
		isPlan bool
		input  string
	}

	specs := []caseSpec{
		{
			name:   "plan_old_keys_only",
			isPlan: true,
			input:  `{"bead":"t-compat-1","actor":"worker","source":"cli","steps":[{"op":"github.pr.merge","target":"github:owner/repo#42","args":{"method":"squash"},"pre":{"head_sha":"0123456789abcdef0123456789abcdef01234567"}}]}`,
		},
		{
			name:   "plan_new_keys_only",
			isPlan: true,
			input:  `{"task":"t-compat-1","actor":"worker","source":"cli","steps":[{"op":"github.pr.merge","target":"github:owner/repo#42","args":{"method":"squash"},"pre":{"head_sha":"0123456789abcdef0123456789abcdef01234567"}}]}`,
		},
		{
			name:   "plan_both_keys_different_new_wins",
			isPlan: true,
			input:  `{"bead":"t-old","task":"t-new","actor":"worker","steps":[{"op":"opaque","text":"echo ok"}]}`,
		},
		{
			name:   "plan_both_keys_same_value",
			isPlan: true,
			input:  `{"bead":"t-same","task":"t-same","actor":"worker","steps":[{"op":"opaque","text":"echo same"}]}`,
		},
		{
			name:   "plan_authority_new_key",
			isPlan: true,
			input:  `{"task":"t-auth-1","authority":{"task_incarnation":3,"child_instance_id":"ci-1","decision_id":"dec-1","decision_rev":2,"receipt_id":"rcpt-1","target_id":"tgt-1","attempt":1,"slot_ids":["slot-b","slot-a"],"intent_keys":["ik-1"],"use_until":"2026-12-21T12:00:00Z","standalone":true,"standalone_proof":"proof-1"},"steps":[{"op":"opaque","text":"run"}]}`,
		},
		{
			name:   "plan_authority_old_key",
			isPlan: true,
			input:  `{"bead":"t-auth-1","authority":{"bead_incarnation":3,"child_instance_id":"ci-1","decision_id":"dec-1","decision_rev":2,"receipt_id":"rcpt-1","target_id":"tgt-1","attempt":1,"slot_ids":["slot-b","slot-a"],"intent_keys":["ik-1"],"use_until":"2026-12-21T12:00:00Z","standalone":true,"standalone_proof":"proof-1"},"steps":[{"op":"opaque","text":"run"}]}`,
		},
		{
			name:   "plan_authority_both_keys_new_wins",
			isPlan: true,
			input:  `{"task":"t-auth-2","authority":{"bead_incarnation":2,"task_incarnation":5,"attempt":4},"steps":[{"op":"opaque","text":"run"}]}`,
		},
		{
			name:   "plan_step_op_task_hold",
			isPlan: true,
			input:  `{"task":"t-hold-1","steps":[{"op":"task.hold","target":"t-hold-1","args":{"reason":"wait"}}]}`,
		},
		{
			name:   "plan_step_op_legacy_hold",
			isPlan: true,
			input:  `{"bead":"t-hold-1","steps":[{"op":"bead.hold","target":"t-hold-1","args":{"reason":"wait"}}]}`,
		},
		{
			name:   "plan_string_escaping",
			isPlan: true,
			input:  `{"task":"t-esc","steps":[{"op":"opaque","text":"quote:\" slash:\\ html:<tag>&\"val\" unicode:café—日本語🚀 ctrl:\u0007\t\n\u001f","args":{"k<&>":"a < b & c > d"}}]}`,
		},
		{
			name:   "plan_numbers_ints",
			isPlan: true,
			input:  `{"task":"t-ints","authority":{"task_incarnation":9007199254740991,"decision_rev":-42,"attempt":0},"steps":[{"op":"opaque","text":"zero-class","class":0},{"op":"opaque","text":"neg-class","class":-1},{"op":"opaque","text":"pos-class","class":9}]}`,
		},
		{
			name:   "non_plan_numbers_with_float",
			isPlan: false,
			input:  `{"task":"t-float","authority":{"task_incarnation":0},"zero":0,"neg":-42,"large":9007199254740991,"float":1.5,"neg_float":-0.25}`,
		},
		{
			name:   "plan_null_and_empty_members",
			isPlan: true,
			input:  `{"task":"t-empty-1","authority":null,"steps":[{"op":"opaque","text":"noop","args":{},"pre":{}}]}`,
		},
		{
			name:   "plan_empty_steps_and_authority_empties",
			isPlan: true,
			input:  `{"task":"t-empty-2","authority":{"task_incarnation":1,"slot_ids":[],"intent_keys":null},"steps":[]}`,
		},
		{
			name:   "non_plan_null_and_empty_members",
			isPlan: false,
			input:  `{"task":"t-empty-3","null_val":null,"empty_obj":{},"empty_arr":[],"nested":{"a":null,"b":{},"c":[]}}`,
		},
		{
			name:   "plan_args_key_ordering",
			isPlan: true,
			input:  `{"task":"t-order","steps":[{"op":"opaque","text":"sort","args":{"zebra":"1","alpha":"2","middle":"3","B_upper":"4","a_lower":"5","0_digit":"6","task":"map-key-stays"},"pre":{"z_pre":"z","a_pre":"a"}}]}`,
		},
	}

	byName := make(map[string]compatCaseFixture, len(specs))
	cases := make([]compatCaseFixture, 0, len(specs))

	for _, spec := range specs {
		var compactBuf bytes.Buffer
		if err := json.Compact(&compactBuf, []byte(spec.input)); err != nil {
			t.Fatalf("case %q: invalid input JSON: %v", spec.name, err)
		}
		rawInput := compactBuf.Bytes()
		oldView := compatjson.OldViewOf(rawInput, Plan{})

		fc := compatCaseFixture{
			Name:    spec.name,
			Input:   json.RawMessage(append([]byte(nil), rawInput...)),
			OldView: string(oldView),
		}

		if spec.isPlan {
			p, err := decodePlanOnly(rawInput)
			if err != nil {
				t.Fatalf("case %q: decodePlanOnly failed: %v", spec.name, err)
			}
			canon, err := p.canonical()
			if err != nil {
				t.Fatalf("case %q: canonical failed: %v", spec.name, err)
			}
			digest, err := p.digest()
			if err != nil {
				t.Fatalf("case %q: digest failed: %v", spec.name, err)
			}
			if want := sha256Hex(canon); digest != want {
				t.Fatalf("case %q: p.digest()=%s != sha256(canonical)=%s", spec.name, digest, want)
			}
			fc.Canonical = string(canon)
			fc.SHA256 = digest
		} else {
			if _, err := decodePlanOnly(rawInput); err == nil {
				t.Fatalf("case %q: marked non-plan but decoded as Plan", spec.name)
			}
			fc.SHA256 = sha256Hex(oldView)
		}

		cases = append(cases, fc)
		byName[fc.Name] = fc
	}

	// Verify paired equivalences produced by the Go implementation.
	pairs := [][2]string{
		{"plan_old_keys_only", "plan_new_keys_only"},
		{"plan_authority_new_key", "plan_authority_old_key"},
		{"plan_step_op_task_hold", "plan_step_op_legacy_hold"},
	}
	for _, pair := range pairs {
		a, b := byName[pair[0]], byName[pair[1]]
		if a.Canonical != b.Canonical || a.SHA256 != b.SHA256 {
			t.Fatalf("expected %s and %s to produce identical canonical/sha256:\n  %s: %s (%s)\n  %s: %s (%s)",
				pair[0], pair[1], pair[0], a.Canonical, a.SHA256, pair[1], b.Canonical, b.SHA256)
		}
	}
	if !strings.Contains(byName["plan_both_keys_different_new_wins"].Canonical, `"bead":"t-new"`) {
		t.Fatalf("new key did not win in plan_both_keys_different_new_wins: %s", byName["plan_both_keys_different_new_wins"].Canonical)
	}
	if !strings.Contains(byName["plan_authority_both_keys_new_wins"].Canonical, `"bead_incarnation":5`) {
		t.Fatalf("new key did not win in plan_authority_both_keys_new_wins: %s", byName["plan_authority_both_keys_new_wins"].Canonical)
	}
	if !strings.Contains(byName["plan_args_key_ordering"].Canonical, `"task":"map-key-stays"`) {
		t.Fatalf("map key named task should not be renamed: %s", byName["plan_args_key_ordering"].Canonical)
	}

	if err := writeFixtureJSON(compatCasesFilePath, cases); err != nil {
		t.Fatalf("write %s: %v", compatCasesFilePath, err)
	}
	t.Logf("wrote %s (%d synthetic cases)", compatCasesFilePath, len(cases))
	if len(cases) < 12 {
		t.Fatalf("expected at least 12 compat cases, got %d", len(cases))
	}
}
