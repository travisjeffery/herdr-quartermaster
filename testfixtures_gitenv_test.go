package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cached repo templates are snapshotted right after `git commit`. A
// detached `git maintenance run --auto` would create and remove
// .git/objects/maintenance.lock during that walk, and the sync.Once would
// cache the resulting lstat error for every test using the template.
func TestTemplateGitStartsNoAutoMaintenance(t *testing.T) {
	repo := t.TempDir()
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("GIT_TRACE", trace)
	if err := runTemplateGit(repo, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runTemplateGit(repo, "add", "f"); err != nil {
		t.Fatal(err)
	}
	if err := runTemplateGit(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "built-in: git commit") {
		t.Fatalf("GIT_TRACE did not record the commit:\n%s", b)
	}
	if strings.Contains(string(b), "maintenance run") {
		t.Fatalf("template git started auto-maintenance:\n%s", b)
	}
}
