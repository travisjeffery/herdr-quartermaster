package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlainStoreMigrationRequiresRecentBackup(t *testing.T) {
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

	// A fresh store and an already-plain store need nothing.
	if err := plainStoreBackupCheck(now, 0, dir); err != nil {
		t.Fatalf("fresh store: %v", err)
	}
	if err := plainStoreBackupCheck(now, plainStoreMigration, dir); err != nil {
		t.Fatalf("plain store: %v", err)
	}

	// A store at 10 with no backup, an old one, or an incomplete recent one is refused.
	if err := plainStoreBackupCheck(now, 10, dir); err == nil || !strings.Contains(err.Error(), "--i-have-a-backup") {
		t.Fatalf("no backup: %v", err)
	}
	write("quartermaster-2026-12-14T03-30-00Z.dump", true)
	write("quartermaster-2026-12-16T21-00-00Z-pre-plain-store.dump", false)
	err := plainStoreBackupCheck(now, 10, dir)
	if err == nil || !strings.Contains(err.Error(), "quartermaster-2026-12-14T03-30-00Z.dump") {
		t.Fatalf("old or incomplete backup: %v", err)
	}

	// A complete backup within the window lets it through.
	write("quartermaster-2026-12-16T21-30-00Z-pre-plain-store.dump", true)
	if err := plainStoreBackupCheck(now, 10, dir); err != nil {
		t.Fatalf("recent complete backup: %v", err)
	}
}
