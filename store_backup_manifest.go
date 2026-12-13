package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

const (
	backupParityManifestSuffix   = ".parity.json"
	maxBackupParityManifestBytes = 32 << 20 // 32 MiB hard cap for parity manifests
)

func backupParityManifestPath(archivePath string) string {
	return archivePath + backupParityManifestSuffix
}

func writeBackupParityManifest(archivePath string, manifest postgres.BackupParityManifest) (string, error) {
	parityPath := backupParityManifestPath(archivePath)
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode backup parity manifest: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeStorePrivateFile(parityPath, raw); err != nil {
		return "", fmt.Errorf("write backup parity manifest %s: %w", parityPath, err)
	}
	return parityPath, nil
}

func readAndVerifyBackupParityManifest(archivePath, archiveSHA256, database string) (string, postgres.BackupParityManifest, error) {
	archInfo, err := os.Stat(archivePath)
	if err != nil {
		return "", postgres.BackupParityManifest{}, fmt.Errorf("stat backup archive %s: %w", archivePath, err)
	}
	if !archInfo.Mode().IsRegular() {
		return "", postgres.BackupParityManifest{}, fmt.Errorf("backup archive %s is not a regular file", archivePath)
	}

	parityPath := backupParityManifestPath(archivePath)
	f, err := os.OpenFile(parityPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("missing backup row-parity manifest %s (take a fresh 'quartermaster store backup' to generate one)", parityPath)
		}
		if errors.Is(err, syscall.ELOOP) {
			return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("refusing symlink backup parity manifest %s", parityPath)
		}
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("open backup parity manifest %s: %w", parityPath, err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("stat backup parity manifest %s: %w", parityPath, err)
	}
	if !fi.Mode().IsRegular() {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("backup parity manifest %s is not a regular file", parityPath)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxBackupParityManifestBytes+1))
	if err != nil {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("read backup parity manifest %s: %w", parityPath, err)
	}
	if len(raw) > maxBackupParityManifestBytes {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("backup parity manifest %s exceeds %d byte limit", parityPath, maxBackupParityManifestBytes)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var manifest postgres.BackupParityManifest
	if err := dec.Decode(&manifest); err != nil {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("parse backup parity manifest %s: %w", parityPath, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("unexpected trailing data in backup parity manifest %s", parityPath)
	}

	if err := manifest.Validate(filepath.Base(archivePath), archiveSHA256, archInfo.Size(), database); err != nil {
		return parityPath, postgres.BackupParityManifest{}, fmt.Errorf("invalid backup parity manifest %s: %w", parityPath, err)
	}
	return parityPath, manifest, nil
}

func verifyRestoredRowParity(ctx context.Context, socketDir string, port int, database string, manifest postgres.BackupParityManifest) (postgres.BackupParitySnapshot, postgres.BackupParityDiff, error) {
	restored, err := postgres.CollectBackupParityFromLocal(ctx, socketDir, port, database, "")
	if err != nil {
		return postgres.BackupParitySnapshot{}, postgres.BackupParityDiff{}, fmt.Errorf("collect restored row-parity snapshot: %w", err)
	}
	diff := postgres.CompareBackupParity(manifest, restored)
	return restored, diff, nil
}
