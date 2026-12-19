package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatedMigrationsRequireRecentBackup(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	write := func(name string, companions bool) {
		t.Helper()
		files := []string{name}
		if companions {
			files = append(files, name+".sha256", name+".parity.json")
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// A fresh store and a store past every gated migration need nothing.
	if err := gatedMigrationBackupCheck(now, 0, dir); err != nil {
		t.Fatalf("fresh store: %v", err)
	}
	if err := gatedMigrationBackupCheck(now, taskNamesMigration, dir); err != nil {
		t.Fatalf("current store: %v", err)
	}

	// A store at 10 meets migration 11 first, so the refusal names that one
	// and its tag even though 15 is also ahead of it.
	err := gatedMigrationBackupCheck(now, 10, dir)
	if err == nil || !strings.Contains(err.Error(), "--i-have-a-backup") ||
		!strings.Contains(err.Error(), "migration 11") || !strings.Contains(err.Error(), "pre-plain-store") {
		t.Fatalf("no backup at 10: %v", err)
	}
	// A store at 14 has only the column rename ahead of it, and that refusal
	// has to say rolling back means restoring the backup.
	err = gatedMigrationBackupCheck(now, 14, dir)
	if err == nil || !strings.Contains(err.Error(), "migration 15") ||
		!strings.Contains(err.Error(), "pre-task-names") ||
		!strings.Contains(err.Error(), "restoring this backup") {
		t.Fatalf("no backup at 14: %v", err)
	}

	write("quartermaster-2026-12-14T03-30-00Z.dump", true)
	write("quartermaster-2026-12-16T21-00-00Z-pre-task-names.dump", false)
	err = gatedMigrationBackupCheck(now, 14, dir)
	if err == nil || !strings.Contains(err.Error(), "quartermaster-2026-12-14T03-30-00Z.dump") {
		t.Fatalf("old or incomplete backup: %v", err)
	}

	// A complete backup within the window lets either through.
	write("quartermaster-2026-12-16T21-30-00Z-pre-task-names.dump", true)
	for _, head := range []int{10, plainStoreMigration, 14} {
		if err := gatedMigrationBackupCheck(now, head, dir); err != nil {
			t.Fatalf("recent complete backup at %d: %v", head, err)
		}
	}
}
