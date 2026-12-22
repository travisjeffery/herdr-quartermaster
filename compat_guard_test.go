package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The repository calls a task a task (GitHub issue 434). Phase A renamed the
// code, B2 dropped the old name from every writer, B3 renamed the store
// schema, and C removed the bd shim, the SSH proxy, bd-compat and bd's own
// environment. Issue 434 said this allowlist would be empty after C. It
// isn't, and the reason is worth stating plainly, because B2 made a
// deliberate decision that C shouldn't quietly undo: stored things keep
// their readers.
//
// An environment isn't a file on disk, so BEADS_DIR and BEADS_ACTOR went
// outright. A config file, a state file, a stored plan and a migration are
// files on disk, and they outlive the build that wrote them. Emptying this
// list would mean deleting exactly the reader compatibility B2 kept on
// purpose, and in one case it would move digests that approvals and
// idempotency keys are already bound to. So each remainder is here for a
// reason:
//
//   - Reader tags and wire names (JSON keys, TOML keys, event kinds, plan
//     ops, error codes, MCP names), with the fixtures written in them. A
//     reader accepts either spelling and the new one wins. The digest view
//     is the sharp end of this: hashing normalizes back through the old tags,
//     so a plan stored before the rename keeps its digest.
//   - The migrations, which are immutable history, and the B3 upgrade test,
//     which has to seed a store at 14 in 14's own words to prove 0015.
//   - QUARTERMASTER_BEAD, a reader fallback for a pane an earlier build
//     started. Nothing writes it.
//   - bd's variable names where a scrubber, a validator or a test names them
//     in order to take them out or refuse them, and the verifier's deny rules
//     for mutating bd subcommands. Nothing reads them as identity. The
//     fixture names that used to sit here are gone: tests stub tasks-stub now.
//   - Historical design records, which describe decisions as they were made.
//     docs/design/worker-hosts.md carries a note saying its proxy phases are
//     superseded rather than a rewrite that pretends they weren't decided.
//   - The old flag names in the test that proves they're gone, and the rename
//     script itself.
//
// The DOM attributes and CSS class left with B2, since the server and the
// page come from the same build. This guard fails when the old word appears
// anywhere else, so it does not creep back. To rename a file or package from
// a branch cut before the rename, run scripts/rename-bead-to-task.py on it.

// compatGuardFiles are whole files and directories the guard skips.
var compatGuardFiles = []string{
	"compat_guard_test.go",                                 // this guard
	"compat_wire_test.go",                                  // pins the kept wire names
	"scripts/rename-bead-to-task.py",                       // the rename itself
	"internal/store/postgres/migrations/",                  // immutable history: 0001 to 0014 say what they created, 0015 renames it
	"internal/store/postgres/task_names_migration_test.go", // seeds a store at 14 to prove 0015
	"testdata/protocol/",                                   // persisted state fixtures
	"crates/qm-compat/",                                    // the Rust compatibility surface: the bead-to-task key mapping is its data, as in internal/compatjson
	"docs/images/",                                         // screenshots, redrawn by scripts/demo/screenshots.sh
	"docs/legacy-lessons-export.md",                        // verbatim export of the legacy lesson pool: a historical record, written in the vocabulary of its era
}

// compatGuardAllowed are the kept names, each an exact string or a narrow
// pattern; every match is removed from a line before the guard looks for
// the old word in what is left.
var compatGuardAllowed = []*regexp.Regexp{
	// Environment variables: the pane fallback a reader still accepts, bd's
	// own names where something scrubs or refuses them, and QM_BEAD in a
	// design record.
	regexp.MustCompile(`\b(?:QUARTERMASTER_BEAD|BEADS_DIR|BEADS_ACTOR|BEADS_DB|BEADS_DOLT_SERVER_MODE|QM_BEAD)\b`),
	regexp.MustCompile(`\bBEADS_(?:\*|\b|")`), // the BEADS_ prefix a stale legacy environment is scrubbed by
	// Flag names.
	regexp.MustCompile(`(?:^|[^\w-])--?beads?\b`),
	// Struct tags: JSON keys and TOML config keys.
	regexp.MustCompile(`\b(?:json|toml):"[A-Za-z_]*(?:bead|Bead)[a-z_]*(?:,omitempty)?"`),
	// JSON keys, query parameters, key=value output.
	regexp.MustCompile(`\\?["'` + "`" + `]beads?\\?["'` + "`" + `]`),
	regexp.MustCompile(`\bbeads?=`),
	// snake_case wire names: JSON fields, config keys, event
	// kinds, error codes, MCP names, and the legacy bd file names design
	// documents cite.
	regexp.MustCompile(`\b(?:bead_id|bead_status|bead_closed|bead_kind|bead_note|bead_scope|bead_title|bead_updated|bead_incarnation|bead_snapshot|beads_at|beads_more|beads_dir|allowed_beads|live_beads|last_bead_id|active_bead|own_bead|target_bead|spawned_bead|rpc_bead|rollout_bead|impl_bead|holder_bead|reviewer_bead|pending_resolve_beads|source_beads|outside_bead_scope|invalid_worker_bead_env|invalid_spec_bead|harness_bead|config_beads|mutable_bead_scope_rechecked_on_submit_and_cancel_replay|beads_authority\.go|beads_dolt\.go|beads_mysql\.go|beads_cache\.go|beads_dolt|beads_mysql|beads_file)\b`),
	regexp.MustCompile(`\\n(?:beads_dir|allowed_beads)\b`), // the same config keys after an escaped newline
	// Plan ops and the event reason.
	regexp.MustCompile(`\bbead\.(?:close|hold|resume)\b|\bbead-closed\b`),
	regexp.MustCompile(`\bplan_step_op_bead_(?:close|hold|resume)\b`), // the same plan ops as fixture case names in the digest generator test
	// State-directory, legacy database and fixture file names.
	regexp.MustCompile(`(?:^|[^\w)\]])\.beads\b|\bbeads-cache\b|\bbeads-key\b|\bqm-beads\b|\bbeads?\.(?:json|jsonl|db|role)\b`),
	// The capitalized old word itself, in the table that maps a key to its
	// new name (internal/compatjson) and Thread's "Bead" key.
	regexp.MustCompile(`"Beads?"`),
	// The rename script's name.
	regexp.MustCompile(`rename-bead-to-task\.py`),
}

// compatGuardWebAllowed are the JSON properties the web UI and the pi
// extensions read and write, and the CSS class, in their JavaScript,
// TypeScript and CSS.
var compatGuardWebAllowed = regexp.MustCompile(`\.beads?\b|\bbeads?\??:`)

// compatGuardTestValues are made-up ids and paths in tests' fixtures.
var compatGuardTestValues = regexp.MustCompile(`/(?:custom|fixture|tmp|evil)/beads\b|"(?:coordinator-bead|other-bead|other-bead-shift-1|missing-bead|cross-bead|k-bad-bead|secret-bead-value|rep-blank-beads|rep-null-beads|rep-null-res-beads|sig-cnobead|lse-cnobead|/tmp/bead-status|bead-reopened|legacy-beads|fixture-beads|frozen-beads|configured-beads|must-not-use-beads|Bead)"`)

var compatGuardWord = regexp.MustCompile(`(?i)bead`)

func TestNoBeadOutsideCompatSurfaces(t *testing.T) {
	out, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("git ls-files: %v", err)
	}
	var bad []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f == "" || compatGuardSkip(f) {
			continue
		}
		fh, err := os.Open(f)
		if err != nil {
			continue // deleted in the work tree
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if !compatGuardWord.MatchString(line) {
				continue
			}
			for _, re := range compatGuardAllowed {
				line = re.ReplaceAllString(line, "")
			}
			switch filepath.Ext(f) {
			case ".js", ".mjs", ".ts", ".css":
				line = compatGuardWebAllowed.ReplaceAllString(line, "")
			}
			if strings.HasSuffix(f, "_test.go") || strings.HasSuffix(f, ".py") {
				line = compatGuardTestValues.ReplaceAllString(line, "")
			}
			line = strings.ReplaceAll(line, "DescribeAddresses", "") // "beAd", a different word
			if compatGuardWord.MatchString(line) {
				bad = append(bad, f+":"+strconv.Itoa(n)+": "+strings.TrimSpace(sc.Text()))
			}
		}
		fh.Close()
	}
	if len(bad) > 0 {
		if len(bad) > 50 {
			bad = append(bad[:50], "…")
		}
		t.Fatalf("the old word for a task outside the compatibility surfaces (run scripts/rename-bead-to-task.py, or add a kept wire name to compatGuardAllowed):\n%s", strings.Join(bad, "\n"))
	}
}

func compatGuardSkip(f string) bool {
	if filepath.Base(f) == "compat_names.go" {
		return true // generated: the kept names themselves
	}
	for _, p := range compatGuardFiles {
		if f == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(f, p)) {
			return true
		}
	}
	return false
}
