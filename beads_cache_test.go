package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func setupBeadsCacheFixture(t *testing.T, beadsJSON, readyJSON string) (beadsDir, binDir, countFile string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(root, "state"))
	beadsDir = filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded","dolt_database":"demo"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("task-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	binDir = filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	countFile = filepath.Join(root, "bd.calls")
	listFile := filepath.Join(root, "list.json")
	readyFile := filepath.Join(root, "ready.json")
	if err := os.WriteFile(listFile, []byte(beadsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyFile, []byte(readyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	script := `#!/bin/sh
echo "$*" >> ` + shellQuote(countFile) + `
case "$1" in
  list) cat ` + shellQuote(listFile) + ` ;;
  ready) cat ` + shellQuote(readyFile) + ` ;;
  note|update|label|dep) exit 0 ;;
  create) echo '{"id":"task-9","title":"Created","status":"open"}' ;;
  *) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEADS_DIR", beadsDir)
	return beadsDir, binDir, countFile
}

func readCallCount(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

func TestBeadsCacheHitAndInvalidation(t *testing.T) {
	fixture := `[
		{"id":"task-1","title":"Active item","status":"in_progress","priority":1,"issue_type":"task","labels":["alpha"]},
		{"id":"task-2","title":"Next item","status":"open","priority":2,"issue_type":"task","labels":["next"]},
		{"id":"task-3","title":"Backlog item","status":"open","priority":3,"issue_type":"task"}
	]`
	readyFixture := `[{"id":"task-2","title":"Next item","status":"open","priority":2,"issue_type":"task","labels":["next"]}]`
	beadsDir, _, countFile := setupBeadsCacheFixture(t, fixture, readyFixture)

	// Cold NonClosed spawns bd once and populates the disk snapshot cache.
	got1, err := (Beads{}).NonClosed()
	if err != nil {
		t.Fatalf("first NonClosed: %v", err)
	}
	if len(got1) != 3 {
		t.Fatalf("got %d beads, want 3", len(got1))
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("bd calls after cold NonClosed = %d, want 1", n)
	}

	// Second NonClosed with unchanged .beads/last-touched hits cache with zero bd spawns.
	got2, err := (Beads{}).NonClosed()
	if err != nil {
		t.Fatalf("second NonClosed: %v", err)
	}
	if len(got2) != 3 || got2[0].ID != "task-1" || got2[1].ID != "task-2" {
		t.Fatalf("cached NonClosed mismatch: %+v", got2)
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("bd calls after warm NonClosed = %d, want 1", n)
	}

	// Active() and Next() derive from the warm NonClosed() cache with zero bd spawns.
	active, err := (Beads{}).Active()
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if len(active) != 1 || active[0].ID != "task-1" {
		t.Fatalf("derived Active = %+v, want [task-1]", active)
	}
	next, err := (Beads{}).Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(next) != 1 || next[0].ID != "task-2" {
		t.Fatalf("derived Next = %+v, want [task-2]", next)
	}
	// Equivalent status list in another order shares the same cache entry.
	altOrder, err := (Beads{}).list("--status", "open,in_progress,blocked,needs_me")
	if err != nil {
		t.Fatalf("altOrder list: %v", err)
	}
	if len(altOrder) != 3 {
		t.Fatalf("altOrder len = %d, want 3", len(altOrder))
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("bd calls after Active/Next/altOrder = %d, want 1", n)
	}

	// Ready() misses once, then hits cache with zero bd spawns.
	r1, err := (Beads{}).Ready()
	if err != nil || len(r1) != 1 || r1[0].ID != "task-2" {
		t.Fatalf("first Ready = %+v, err=%v", r1, err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("bd calls after cold Ready = %d, want 2", n)
	}
	r2, err := (Beads{}).Ready()
	if err != nil || len(r2) != 1 || r2[0].ID != "task-2" {
		t.Fatalf("warm Ready = %+v, err=%v", r2, err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("bd calls after warm Ready = %d, want 2", n)
	}

	// Updating .beads/last-touched invalidates immediately.
	future := time.Now().Add(2 * time.Second)
	ltPath := filepath.Join(beadsDir, "last-touched")
	if err := os.WriteFile(ltPath, []byte("task-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ltPath, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatalf("NonClosed after last-touched change: %v", err)
	}
	if n := readCallCount(countFile); n != 3 {
		t.Fatalf("bd calls after last-touched change = %d, want 3", n)
	}

	// Updating metadata.json mtime invalidates immediately.
	metaPath := filepath.Join(beadsDir, "metadata.json")
	later := future.Add(2 * time.Second)
	if err := os.Chtimes(metaPath, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatalf("NonClosed after metadata change: %v", err)
	}
	if n := readCallCount(countFile); n != 4 {
		t.Fatalf("bd calls after metadata mtime change = %d, want 4", n)
	}

	// Removing last-touched bypasses cache completely on every call.
	if err := os.Remove(ltPath); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 6 {
		t.Fatalf("bd calls without last-touched = %d, want 6", n)
	}
}

func TestBeadsCacheEmbeddedManifestInvalidation(t *testing.T) {
	beadsDir, _, countFile := setupBeadsCacheFixture(t, `[{"id":"task-1","status":"open"}]`, `[]`)
	manifestPath := filepath.Join(beadsDir, "embeddeddolt", "demo", ".dolt", "noms", "manifest")
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte("5:__DOLT__:rootA:lockA"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}

	// Bumping only manifest mtime (as read-only bd does) keeps cache warm.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(manifestPath, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("manifest mtime-only bump should stay cached, calls = %d", n)
	}

	// Changing manifest root-hash content (e.g. `bd label add`) invalidates immediately
	// even when .beads/last-touched is unchanged.
	if err := os.WriteFile(manifestPath, []byte("5:__DOLT__:rootB:lockB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).NonClosed(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("manifest content change must invalidate cache, calls = %d", n)
	}
}

func TestBeadsCacheWritesUseCLIAndInvalidate(t *testing.T) {
	_, _, countFile := setupBeadsCacheFixture(t, `[{"id":"task-1","status":"open"}]`, `[]`)
	bd := Beads{}
	if _, err := bd.NonClosed(); err != nil {
		t.Fatal(err)
	}
	if err := bd.SetLabel("task-1", "next", true); err != nil {
		t.Fatal(err)
	}
	if _, err := bd.NonClosed(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected list + label + list (3 bd calls), got %d:\n%s", len(lines), string(raw))
	}
	if !strings.HasPrefix(lines[1], "label add task-1 next") {
		t.Fatalf("second call = %q, want label add", lines[1])
	}
}

func TestBeadsCacheSkipsTimeWindowedQueriesAndHandlesCorruptEntry(t *testing.T) {
	beadsDir, _, countFile := setupBeadsCacheFixture(t, `[{"id":"task-1","status":"closed"}]`, `[]`)
	bd := Beads{}
	since := time.Now().UTC().Format(time.RFC3339)
	if _, err := bd.list("--status", StatusClosed, "--closed-after", since); err != nil {
		t.Fatal(err)
	}
	if _, err := bd.list("--status", StatusClosed, "--closed-after", since); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("time-windowed queries should not cache: calls = %d, want 2", n)
	}

	// Corrupt cache file falls back cleanly to bd and repairs itself.
	p := beadsCachePath(beadsDir, nonClosedCacheKey())
	if err := writeCacheAtomic(p, []byte("{corrupt json")); err != nil {
		t.Fatal(err)
	}
	got, err := bd.NonClosed()
	if err != nil || len(got) != 1 {
		t.Fatalf("NonClosed with corrupt cache = %+v, err=%v", got, err)
	}
	if _, err := bd.NonClosed(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 3 {
		t.Fatalf("repaired cache should hit on next call: calls = %d, want 3", n)
	}
}

func TestBeadsCacheDoesNotPoisonOnConcurrentWrite(t *testing.T) {
	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(root, "state"))
	beadsDir := filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ltPath := filepath.Join(beadsDir, "last-touched")
	if err := os.WriteFile(ltPath, []byte("task-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	countFile := filepath.Join(root, "bd.calls")
	// Fake bd mutates last-touched mid-call on the first invocation (simulating a
	// concurrent writer) and returns a stale snapshot. Quartermaster must not
	// persist that stale snapshot under the newer stamp.
	script := `#!/bin/sh
echo "$*" >> ` + shellQuote(countFile) + `
n=$(wc -l < ` + shellQuote(countFile) + `)
if [ "$n" -eq 1 ]; then
  printf 'task-2\n' > ` + shellQuote(ltPath) + `
  echo '[{"id":"task-1","status":"open","title":"stale"}]'
else
  echo '[{"id":"task-2","status":"open","title":"fresh"}]'
fi
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEADS_DIR", beadsDir)

	got1, err := (Beads{}).NonClosed()
	if err != nil || len(got1) != 1 || got1[0].Title != "stale" {
		t.Fatalf("first call = %+v, err=%v", got1, err)
	}
	got2, err := (Beads{}).NonClosed()
	if err != nil || len(got2) != 1 || got2[0].Title != "fresh" {
		t.Fatalf("second call should re-query and see fresh bead, got %+v, err=%v", got2, err)
	}
	// Third call hits the clean cache written by the second call.
	got3, err := (Beads{}).NonClosed()
	if err != nil || len(got3) != 1 || got3[0].Title != "fresh" {
		t.Fatalf("third call = %+v, err=%v", got3, err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("bd calls = %d, want 2", n)
	}
}

func TestBeadsCacheReadyMaxAge(t *testing.T) {
	beadsDir, _, countFile := setupBeadsCacheFixture(t, `[]`, `[{"id":"task-1","status":"open"}]`)
	if _, err := (Beads{}).Ready(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}
	// Backdate SavedAt past readyCacheMaxAge.
	p := beadsCachePath(beadsDir, "ready:30")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var entry beadsCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
	entry.SavedAt = time.Now().UTC().Add(-readyCacheMaxAge - 5*time.Second)
	updated, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCacheAtomic(p, updated); err != nil {
		t.Fatal(err)
	}
	if _, err := (Beads{}).Ready(); err != nil {
		t.Fatal(err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("expired Ready cache should refresh: calls = %d, want 2", n)
	}
}

func TestListCacheKeyNormalization(t *testing.T) {
	k1, ok1 := listCacheKey([]string{"--status", "open,in_progress,needs_me,blocked"})
	k2, ok2 := listCacheKey([]string{"--status", "blocked,needs_me,open,in_progress"})
	if !ok1 || !ok2 || k1 != k2 {
		t.Fatalf("normalized keys mismatch: %q (%v) vs %q (%v)", k1, ok1, k2, ok2)
	}
	if _, ok := listCacheKey([]string{"--status", "closed", "--closed-after", "2026-01-01T00:00:00Z"}); ok {
		t.Fatal("expected --closed-after query to be non-cacheable")
	}
	if !slices.Contains([]string{k1}, nonClosedCacheKey()) {
		t.Fatalf("nonClosedCacheKey = %q, want %q", nonClosedCacheKey(), k1)
	}
}
