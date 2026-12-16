package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

type bdHarness struct {
	*taskHarness
}

func newBDHarness(backend string) *bdHarness {
	return &bdHarness{taskHarness: newTaskHarness(backend)}
}

func (h *bdHarness) run(t *testing.T, env map[string]string, args ...string) (string, error) {
	t.Helper()
	h.out.Reset()
	e := bdCompatEnv{
		taskEnv: h.env(Config{}, env),
	}
	err := bdCompatCmd(e, args)
	return h.out.String(), err
}

// Retired legacy/Dolt/MySQL backend names fail closed in bd-compat and never
// open a store or exec legacy bd.
func TestBDCompatRefusesRetiredLegacyBackends(t *testing.T) {
	for _, backend := range []string{"legacy", "dolt", "mysql", "beads"} {
		t.Run("configured_"+backend, func(t *testing.T) {
			h := newBDHarness(backend)
			if _, err := h.run(t, nil, "show", "t-1"); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("bdCompatCmd(%q) err = %v, want retired ErrInvalidInput", backend, err)
			}
			if len(h.opened) != 0 {
				t.Fatalf("retired backend %q opened a store: %v", backend, h.opened)
			}
		})
		t.Run("env_"+backend, func(t *testing.T) {
			h := newBDHarness("")
			e := bdCompatEnv{
				taskEnv: taskEnv{
					Getenv: func(k string) string {
						if k == storeBackendEnv {
							return backend
						}
						return ""
					},
					Stdout: h.out,
					Stderr: h.out,
				},
			}
			if err := bdCompatCmd(e, []string{"show", "t-1"}); !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "retired") {
				t.Fatalf("bdCompatCmd(env=%q) err = %v, want retired ErrInvalidInput", backend, err)
			}
		})
	}
}

func TestBDCompatRefusesCloseSQLAndAdmin(t *testing.T) {
	h := newBDHarness(storeBackendPG)
	h.fs.tasks["t-1"] = &store.Task{ID: "t-1", Title: "x", Status: store.StatusOpen}
	if _, err := h.run(t, nil, "close", "t-1", "--reason", "done"); !errors.Is(err, store.ErrCloseRequiresAuthority) || !strings.Contains(err.Error(), "quartermaster close") {
		t.Fatalf("bd close error = %v", err)
	}
	if _, err := h.run(t, nil, "--json", "close", "t-1"); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("bd --json close error = %v", err)
	}
	for _, verb := range []string{"sql", "dolt", "delete", "sync", "init", "gc", "admin", "export"} {
		if _, err := h.run(t, nil, verb, "anything"); !errors.Is(err, store.ErrUnauthorized) {
			t.Errorf("bd %s error = %v", verb, err)
		}
	}
	if _, err := h.run(t, nil, "update", "t-1", "--status", "closed"); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("bd update --status closed error = %v", err)
	}
	if _, err := h.run(t, nil, "update", "t-1", "--claim", "--status", "closed"); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("bd update --claim --status closed error = %v", err)
	}
	if _, err := h.run(t, nil, "update", "t-1", "--claim", "--priority", "9"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("bd update --claim --priority 9 error = %v", err)
	}
	if _, err := h.run(t, nil, "show", "t-1", "--db", "/tmp/other"); err == nil {
		t.Fatalf("bd --db override accepted")
	}
	if _, err := h.run(t, nil, "mol", "pour"); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("unsupported verb error = %v", err)
	}
	if _, err := h.run(t, nil); err == nil {
		t.Fatalf("empty bd-compat accepted")
	}
	if h.fs.tasks["t-1"].Status != store.StatusOpen || h.fs.tasks["t-1"].Assignee != "" {
		t.Fatalf("refusals changed state: %+v", h.fs.tasks["t-1"])
	}
	// update --claim --status closed / invalid flags are refused before reaching the store.
	if slices.ContainsFunc(h.fs.calls, func(c string) bool { return strings.HasPrefix(c, "update") || strings.HasPrefix(c, "claim") }) {
		t.Fatalf("refused update/claim reached the store: %v", h.fs.calls)
	}
}

// bd-compat --json emits exactly the Bead wire shape quartermaster parses.
func TestBDCompatBeadWireParity(t *testing.T) {
	h := newBDHarness(storeBackendPG)
	env := map[string]string{"BEADS_ACTOR": "worker-a"}
	out, err := h.run(t, env, "create", "Wire task", "-t", "feature", "-p", "1", "-d", "body", "--parent", "", "-l", "next", "--repo", "acme", "--json")
	if err != nil {
		t.Fatalf("bd create: %v", err)
	}
	var created Bead
	if err := json.Unmarshal([]byte(out), &created); err != nil || !strings.HasPrefix(created.ID, "acme-") {
		t.Fatalf("bd create --json = %s, %v", out, err)
	}
	id := created.ID
	if _, err := h.run(t, env, "update", id, "--claim"); err != nil {
		t.Fatalf("bd update --claim: %v", err)
	}
	if _, err := h.run(t, env, "note", id, "PR:", "https://example.com/pr/1"); err != nil {
		t.Fatalf("bd note: %v", err)
	}
	if _, err := h.run(t, env, "dep", "add", id, "acme-zzzzz"); err != nil {
		t.Fatalf("bd dep add: %v", err)
	}
	out, err = h.run(t, env, "show", id, "--json")
	if err != nil {
		t.Fatalf("bd show: %v", err)
	}
	var beads []Bead
	if err := json.Unmarshal([]byte(out), &beads); err != nil || len(beads) != 1 {
		t.Fatalf("bd show --json = %s, %v", out, err)
	}
	b := beads[0]
	if b.ID != id || b.Status != StatusInProgress || b.Assignee != "worker-a" || b.Priority != 1 || b.Type != "feature" ||
		b.Notes != "PR: https://example.com/pr/1" || !b.HasLabel("repo:acme") ||
		!slices.Contains(b.Dependencies, Dependency{DependsOn: "acme-zzzzz", Type: "blocks"}) {
		t.Fatalf("bd show bead = %+v", b)
	}
	// Exactly the Bead keys: no extended store fields leak into bd's wire JSON.
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range raw[0] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"assignee", "close_reason", "closed_at", "created_at", "dependencies", "description", "id", "issue_type", "labels", "notes", "parent", "priority", "status", "title", "updated_at"}
	if !slices.Equal(keys, want) {
		t.Fatalf("bd wire keys = %v, want %v", keys, want)
	}

	if out, err := h.run(t, env, "list", "--status", "in_progress", "--json"); err != nil || !strings.Contains(out, `"id": "`+id+`"`) {
		t.Fatalf("bd list = %s, %v", out, err)
	}
	if out, err := h.run(t, env, "list", "--status", "open", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("bd empty list = %q, %v", out, err)
	}
	if out, err := h.run(t, env, "ready", "--json", "-n", "5"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("bd ready = %q, %v", out, err)
	}
	if _, err := h.run(t, env, "--readonly", "note", id, "x"); !errors.Is(err, store.ErrReadOnly) {
		t.Fatalf("bd --readonly note error = %v", err)
	}
	if out, err := h.run(t, env, "-q", "label", "add", id, "rolling-out"); err != nil || out != "" {
		t.Fatalf("bd -q label add = %q, %v", out, err)
	}
	if out, err := h.run(t, env, "count", "--all", "--json"); err != nil || !strings.Contains(out, `"count": 1`) {
		t.Fatalf("bd count = %q, %v", out, err)
	}

	// bd list --status closed --closed-after <ts> and --brief work through bd-compat.
	h.fs.tasks["t-closed-old"] = &store.Task{ID: "t-closed-old", Title: "Old", Status: store.StatusClosed, ClosedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	h.fs.tasks["t-closed-new"] = &store.Task{ID: "t-closed-new", Title: "New", Status: store.StatusClosed, ClosedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}
	h.fs.notes["t-closed-new"] = []store.TaskNote{{TaskID: "t-closed-new", Seq: 1, Body: "note"}}
	if out, err := h.run(t, env, "list", "--status", "closed", "--closed-after", "2026-01-15T00:00:00Z", "--brief", "--json"); err != nil {
		t.Fatalf("bd list --closed-after --brief: %v", err)
	} else {
		var closed []Bead
		if err := json.Unmarshal([]byte(out), &closed); err != nil || len(closed) != 1 || closed[0].ID != "t-closed-new" || closed[0].Notes != "" {
			t.Fatalf("bd list --closed-after --brief = %+v, %v", closed, err)
		}
	}

	// bd blocked honors list filters.
	h.fs.tasks["acme-zzzzz"] = &store.Task{ID: "acme-zzzzz", Title: "Blocker", Status: store.StatusOpen}
	if out, err := h.run(t, env, "blocked", "--label", "repo:acme", "--limit", "1", "--json"); err != nil {
		t.Fatalf("bd blocked --label: %v", err)
	} else {
		var blk []Bead
		if err := json.Unmarshal([]byte(out), &blk); err != nil || len(blk) != 1 || blk[0].ID != id {
			t.Fatalf("bd blocked --label = %+v, %v", blk, err)
		}
	}
	if out, err := h.run(t, env, "blocked", "--label", "repo:other", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("bd blocked --label repo:other = %q, %v", out, err)
	}

	// bd show <missing> --json emits bd's JSON error payload before returning ErrTaskNotFound.
	if out, err := h.run(t, env, "show", "missing-1", "--json"); !errors.Is(err, store.ErrTaskNotFound) || !isBeadNotFound([]byte(out), nil) {
		t.Fatalf("bd show missing --json = %q, err=%v", out, err)
	}
}

func TestBDCompatMemories(t *testing.T) {
	h := newBDHarness(storeBackendPG)
	if _, err := h.run(t, nil, "remember", "Always verify the health endpoint first!", "--json"); err != nil {
		t.Fatalf("bd remember: %v", err)
	}
	key := "always-verify-the-health-endpoint-first"
	if h.fs.memories[key].Value != "Always verify the health endpoint first!" {
		t.Fatalf("memories = %+v", h.fs.memories)
	}
	if _, err := h.run(t, nil, "remember", "--key", "k1", "value", "one"); err != nil {
		t.Fatalf("bd remember --key: %v", err)
	}
	out, err := h.run(t, nil, "recall", "k1", "--json")
	if err != nil {
		t.Fatalf("bd recall: %v", err)
	}
	var resp struct {
		Found bool   `json:"found"`
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil || !resp.Found || resp.Value != "value one" {
		t.Fatalf("bd recall --json = %s, %v", out, err)
	}
	if _, err := h.run(t, nil, "recall", "missing"); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("bd recall missing error = %v", err)
	}
	if out, err := h.run(t, nil, "recall", "missing", "--json"); !errors.Is(err, store.ErrMemoryNotFound) {
		t.Fatalf("bd recall missing --json error = %v", err)
	} else {
		var miss struct {
			Found *bool  `json:"found"`
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(out), &miss); err != nil || miss.Found == nil || *miss.Found || miss.Key != "missing" || miss.Value != "" {
			t.Fatalf("bd recall missing --json payload = %q, %v", out, err)
		}
	}
	if out, err := h.run(t, nil, "prime"); err != nil || strings.Contains(out, "value one") || !strings.Contains(out, "quartermaster memory search <words>") || !strings.Contains(out, "`bd show <id>`") {
		t.Fatalf("bd prime = %q, %v", out, err)
	}
	if _, err := h.run(t, nil, "forget", "k1"); err != nil {
		t.Fatalf("bd forget: %v", err)
	}
	if out, err := h.run(t, nil, "memories"); err != nil || strings.Contains(out, "k1") {
		t.Fatalf("bd memories after forget = %q, %v", out, err)
	}
	if got := memoryKeyFrom("!!!"); got != "memory" {
		t.Fatalf("memoryKeyFrom(!!!) = %q", got)
	}
}

func TestBDShimRunsBDCompat(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv(storeBackendEnv, storeBackendPG)
	shims, err := writeShims("/opt/qm's/quartermaster")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(shims, "bd"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `exec '/opt/qm'\''s/quartermaster' bd-compat "$@"`) || !isShim(filepath.Join(shims, "bd")) {
		t.Fatalf("bd shim:\n%s", b)
	}
	if fi, _ := os.Stat(filepath.Join(shims, "bd")); fi.Mode()&0o111 == 0 {
		t.Fatal("bd shim isn't executable")
	}
	// The real bd lookup skips the shim, so legacy passthrough never loops.
	real := fakeTool(t, "bd", "echo real")
	t.Setenv("PATH", strings.Join([]string{shims, real}, string(os.PathListSeparator)))
	if got, err := realBinary("bd"); err != nil || got != filepath.Join(real, "bd") {
		t.Fatalf("realBinary(bd) = %s, %v", got, err)
	}
	t.Setenv("PATH", shims)
	if _, err := realBinary("bd"); err == nil {
		t.Fatal("found the bd shim as the real bd")
	}
	// bd stays out of the executor-lowered tools.
	if slices.Contains(shimTools, "bd") {
		t.Fatal("bd must not be lowered through the executor")
	}

	// Under the legacy store no bd shim is written, and a stale one is removed.
	t.Setenv(storeBackendEnv, "")
	if _, err := writeShims("/opt/qm's/quartermaster"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shims, "bd")); !os.IsNotExist(err) {
		t.Fatalf("legacy store left shims/bd in place: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shims, "gh")); err != nil {
		t.Fatalf("gh shim missing: %v", err)
	}
}
