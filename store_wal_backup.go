package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Physical base backups and point-in-time recovery for the dedicated store
// (`quartermaster store basebackup` and `quartermaster store recover`), on
// top of the WAL archive in store_wal.go.

const (
	storeBaseBackupFormat       = "quartermaster-store-basebackup/v1"
	storeBaseBackupSubdir       = "base"
	storeBaseBackupManifestName = "manifest.json"
	storeBaseBackupDataDir      = "data"
	storeBaseBackupDefaultWait  = 2 * time.Minute
	storeRecoverDefaultTimeout  = 10 * time.Minute
)

// storeBaseBackupManifest is <backup-dir>/base/<id>/manifest.json, written
// last so its presence marks a complete, verified base backup. It is the
// base-backup half of the identity and frontier contract
// (docs/store-physical-recovery.md).
type storeBaseBackupManifest struct {
	Format                string           `json:"format"`
	ID                    string           `json:"id"`
	InstallationID        string           `json:"installation_id"`
	SystemIdentifier      string           `json:"system_identifier"`
	PGVersionNum          int              `json:"pg_version_num"`
	Timeline              uint32           `json:"timeline"`
	WALSegmentSize        int64            `json:"wal_segment_size"`
	StartLSN              string           `json:"start_lsn"`
	StartWAL              string           `json:"start_wal"`
	CheckpointLSN         string           `json:"checkpoint_lsn"`
	StopLSN               string           `json:"stop_lsn"`
	StopWAL               string           `json:"stop_wal"`
	ArchiveDir            string           `json:"archive_dir"`
	ArchivedThrough       string           `json:"archived_through"`
	MediaLossProtected    bool             `json:"media_loss_protected"`
	FailureDomainOverride string           `json:"failure_domain_override,omitempty"`
	Cluster               storeClusterMeta `json:"cluster"`
	DataDir               string           `json:"data_dir"`
	Verified              []string         `json:"verified"`
	StartedAt             time.Time        `json:"started_at"`
	CompletedAt           time.Time        `json:"completed_at"`

	// Path is the base backup directory (not stored).
	Path string `json:"-"`
}

func (m storeBaseBackupManifest) dataPath() string { return filepath.Join(m.Path, m.DataDir) }

func (m storeBaseBackupManifest) validate() error {
	if m.Format != storeBaseBackupFormat {
		return fmt.Errorf("format %q, want %q", m.Format, storeBaseBackupFormat)
	}
	if m.ID == "" || m.ID != filepath.Base(m.Path) {
		return fmt.Errorf("id %q does not match directory %s", m.ID, filepath.Base(m.Path))
	}
	if m.DataDir != storeBaseBackupDataDir {
		return fmt.Errorf("data_dir %q, want %q", m.DataDir, storeBaseBackupDataDir)
	}
	if m.Cluster.InstallationID != m.InstallationID {
		return errors.New("cluster metadata differs from base backup installation identity")
	}
	if m.InstallationID == "" || m.SystemIdentifier == "" || m.Timeline == 0 || !validWALSegmentSize(m.WALSegmentSize) {
		return errors.New("missing identity, timeline or segment size")
	}
	start, err := parsePGLSN(m.StartLSN)
	if err != nil {
		return err
	}
	stop, err := parsePGLSN(m.StopLSN)
	if err != nil {
		return err
	}
	if stop < start {
		return fmt.Errorf("stop_lsn %s before start_lsn %s", m.StopLSN, m.StartLSN)
	}
	fi, err := os.Lstat(m.dataPath())
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("data directory %s missing", m.dataPath())
	}
	return nil
}

// listStoreBaseBackups returns the valid base backups under backupDir,
// oldest first, and an error for each unusable one.
func listStoreBaseBackups(backupDir string) ([]storeBaseBackupManifest, []error) {
	root := filepath.Join(backupDir, storeBaseBackupSubdir)
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, []error{err}
	}
	var out []storeBaseBackupManifest
	var bad []error
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".") || !ent.IsDir() {
			continue
		}
		m, err := loadStoreBaseBackup(filepath.Join(root, ent.Name()))
		if err != nil {
			bad = append(bad, err)
			continue
		}
		out = append(out, m)
	}
	sortedStoreBaseBackups(out)
	return out, bad
}

func loadStoreBaseBackup(dir string) (storeBaseBackupManifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, storeBaseBackupManifestName))
	if err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("base backup %s: %w", dir, err)
	}
	var m storeBaseBackupManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("base backup %s: parse manifest: %w", dir, err)
	}
	m.Path = dir
	if err := m.validate(); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("base backup %s: %w", dir, err)
	}
	return m, nil
}

// pgBackupLabel is what store basebackup reads from pg_basebackup's
// backup_label.
type pgBackupLabel struct {
	StartLSN      pgLSN
	StartWAL      string
	CheckpointLSN pgLSN
	Timeline      uint32
}

func parsePGBackupLabel(raw string) (pgBackupLabel, error) {
	var l pgBackupLabel
	var haveStart, haveCkpt, haveTLI bool
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ": ")
		if !ok {
			continue
		}
		switch key {
		case "START WAL LOCATION":
			// 0/2000028 (file 000000010000000000000002)
			lsnStr, rest, _ := strings.Cut(val, " ")
			lsn, err := parsePGLSN(lsnStr)
			if err != nil {
				return l, err
			}
			l.StartLSN = lsn
			l.StartWAL = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rest), "(file "), ")")
			haveStart = true
		case "CHECKPOINT LOCATION":
			lsn, err := parsePGLSN(val)
			if err != nil {
				return l, err
			}
			l.CheckpointLSN, haveCkpt = lsn, true
		case "START TIMELINE":
			tli, err := strconv.ParseUint(strings.TrimSpace(val), 10, 32)
			if err != nil || tli == 0 {
				return l, fmt.Errorf("backup_label START TIMELINE %q", val)
			}
			l.Timeline, haveTLI = uint32(tli), true
		}
	}
	if !haveStart || !haveCkpt || !haveTLI {
		return l, errors.New("backup_label lacks START WAL LOCATION, CHECKPOINT LOCATION or START TIMELINE")
	}
	return l, nil
}

// parsePGBackupManifestWAL returns the single WAL range of a backup_manifest.
func parsePGBackupManifestWAL(raw []byte) (uint32, pgLSN, pgLSN, error) {
	var m struct {
		WALRanges []struct {
			Timeline uint32 `json:"Timeline"`
			StartLSN string `json:"Start-LSN"`
			EndLSN   string `json:"End-LSN"`
		} `json:"WAL-Ranges"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, 0, 0, fmt.Errorf("parse backup_manifest: %w", err)
	}
	if len(m.WALRanges) != 1 {
		return 0, 0, 0, fmt.Errorf("backup_manifest has %d WAL ranges, want 1 (a backup across a timeline switch is not supported)", len(m.WALRanges))
	}
	r := m.WALRanges[0]
	start, err := parsePGLSN(r.StartLSN)
	if err != nil {
		return 0, 0, 0, err
	}
	end, err := parsePGLSN(r.EndLSN)
	if err != nil {
		return 0, 0, 0, err
	}
	return r.Timeline, start, end, nil
}

// pgControlFacts reads the system identifier and WAL segment size of a data
// directory with pg_controldata.
func pgControlFacts(ctx context.Context, pgControlData, dataDir string) (string, int64, error) {
	if pgControlData == "" {
		return "", 0, errors.New("pg_controldata is required")
	}
	out, err := runPGCmd(ctx, []string{"LC_ALL=C"}, pgControlData, "-D", dataDir)
	if err != nil {
		return "", 0, fmt.Errorf("pg_controldata %s: %v: %s", dataDir, err, strings.TrimSpace(string(out)))
	}
	var sysID string
	var segSize int64
	for _, line := range strings.Split(string(out), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Database system identifier":
			sysID = val
		case "Bytes per WAL segment":
			segSize, _ = strconv.ParseInt(val, 10, 64)
		}
	}
	if sysID == "" || !validWALSegmentSize(segSize) {
		return "", 0, fmt.Errorf("pg_controldata %s: no system identifier or WAL segment size", dataDir)
	}
	return sysID, segSize, nil
}

// waitStoreWALArchived waits until the archive holds every segment from
// fromSeg through toSeg along timeline tli's path.
func waitStoreWALArchived(ctx context.Context, archiveDir string, tli uint32, fromSeg, toSeg uint64, segSize int64, system string, proof walRangeCheck, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		archive, err := readStoreWALArchive(archiveDir)
		if err != nil {
			return "", err
		}
		path, err := archive.timelinePath(tli)
		if err != nil {
			return "", err
		}
		last, ok, missing := archive.archivedThrough(path, fromSeg, segSize)
		if ok && last >= toSeg {
			err := archive.verifySegments(ctx, path, fromSeg, toSeg, segSize, system, proof)
			if err == nil {
				return walSegmentName(walTimelineForSegment(path, toSeg, segSize), toSeg, segSize), nil
			}
			if !errors.Is(err, errWALPending) || !time.Now().Before(deadline) {
				return "", err
			}
		} else if !time.Now().Before(deadline) {
			return "", fmt.Errorf("the archive still lacks %s after %s (is the archiver failing? see store doctor)", missing, wait)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func storeNewID(prefix string, now time.Time, exists func(string) bool) string {
	base := prefix + now.UTC().Format("2006-01-02T15-04-05Z")
	id := base
	for seq := 1; exists(id); seq++ {
		id = fmt.Sprintf("%s.%02d", base, seq)
	}
	return id
}

func storeRandSuffix() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// ============================================================================
// quartermaster store basebackup
// ============================================================================

type storeBaseBackupOptions struct {
	AllowSameDevice bool
	Wait            time.Duration
}

func storeBaseBackupCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store basebackup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	var o storeBaseBackupOptions
	fs.BoolVar(&o.AllowSameDevice, "allow-same-device", false, "allow a backup or archive dir on PGDATA's device (manifest records media_loss_protected=false)")
	fs.DurationVar(&o.Wait, "wait", storeBaseBackupDefaultWait, "how long to wait for the backup's WAL to reach the archive")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store basebackup: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store basebackup takes no positional arguments, got %q", pos)
	}
	m, err := storeBaseBackup(e, pf, o)
	if err != nil {
		if *asJSON {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
			return &exitError{code: 1}
		}
		return err
	}
	if *asJSON {
		return emitStoreJSON(e.Stdout, struct {
			OK   bool   `json:"ok"`
			Path string `json:"path"`
			storeBaseBackupManifest
		}{true, m.Path, m})
	}
	fmt.Fprintf(e.Stdout, "base backup %s is complete and its WAL is archived\n", m.ID)
	fmt.Fprintf(e.Stdout, "  %s\n", m.Path)
	if !m.MediaLossProtected {
		fmt.Fprintf(e.Stdout, "  WARNING: %s override: not protected against losing the PGDATA volume\n", m.FailureDomainOverride)
	}
	return nil
}

// storeBaseBackup takes a verified physical base backup of the running
// store into <backup-dir>/base/<id>: pg_basebackup (plain format, streamed
// WAL, data checksums verified), pg_verifybackup, then a wait until every
// WAL segment the backup needs is in the archive. Only then is it renamed
// into place with its manifest.json, so a listed backup is always usable
// with the archive.
func storeBaseBackup(e storeOpsEnv, pf storePathFlags, o storeBaseBackupOptions) (storeBaseBackupManifest, error) {
	e = e.withDefaults()
	started := e.Now().UTC()
	if o.Wait <= 0 {
		o.Wait = storeBaseBackupDefaultWait
	}
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	binDir := filepath.Dir(bins.Postgres)
	pgBaseBackup, err := findPGBin(e.Platform, "pg_basebackup", binDir)
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	pgVerifyBackup, err := findPGBin(e.Platform, "pg_verifybackup", binDir)
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	doc, err := storeDoctorWith(e, pf, storeDoctorOptions{RequireWALArchive: true, AllowSameDevice: o.AllowSameDevice})
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	if !doc.OK {
		var failed []string
		for _, c := range doc.Checks {
			if !c.OK {
				failed = append(failed, c.Name+": "+c.Detail)
			}
		}
		return storeBaseBackupManifest{}, fmt.Errorf("store basebackup: doctor failed closed:\n  %s", strings.Join(failed, "\n  "))
	}
	paths := doc.Paths
	if doc.WAL == nil || doc.WAL.Server == nil {
		return storeBaseBackupManifest{}, errors.New("store basebackup: no server WAL state from doctor")
	}
	snap := doc.WAL.Server
	meta, ok, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil || !ok || strings.TrimSpace(meta.InstallationID) == "" {
		return storeBaseBackupManifest{}, fmt.Errorf("store basebackup: cluster metadata %s is missing or invalid: %v", paths.ClusterMetaPath(), err)
	}

	uid := e.Platform.getuid()
	root := filepath.Join(paths.BackupDir, storeBaseBackupSubdir)
	if err := ensureStorePrivateDir(root, uid); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("prepare %s: %w", root, err)
	}
	id := storeNewID("qm-base-", started, func(id string) bool {
		_, err := os.Lstat(filepath.Join(root, id))
		return err == nil
	})
	suffix, err := storeRandSuffix()
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	stage := filepath.Join(root, "."+id+"."+suffix+".tmp")
	if err := ensureStorePrivateDir(stage, uid); err != nil {
		return storeBaseBackupManifest{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(stage)
		}
	}()
	data := filepath.Join(stage, storeBaseBackupDataDir)
	// Plain-format pg_basebackup otherwise targets external tablespaces at
	// their original absolute paths. The dedicated store supports none.
	count, stderr, err := runPGCmdSplit(e.Ctx, nil, "", bins.PSQL, "-XAtw", "-v", "ON_ERROR_STOP=1", "-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database, "-c", "SELECT count(*) FROM pg_tablespace WHERE pg_tablespace_location(oid) <> ''")
	if err != nil || strings.TrimSpace(count) != "0" {
		return storeBaseBackupManifest{}, fmt.Errorf("cannot take physical backup with external or unknown tablespaces: count=%q err=%v %s", strings.TrimSpace(count), err, strings.TrimSpace(stderr))
	}
	if err := storeBaseDevice(paths, stage); err != nil {
		return storeBaseBackupManifest{}, err
	}

	if out, err := runPGCmd(e.Ctx, nil, pgBaseBackup,
		"-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port),
		"-D", data, "-Fp", "-X", "stream", "--checkpoint=fast",
		"-l", "quartermaster "+id, "-w",
	); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("pg_basebackup failed: %v: %s (pg_hba.conf needs the managed `local replication` line: rerun store init --force-config)", err, strings.TrimSpace(string(out)))
	}
	if out, err := runPGCmd(e.Ctx, nil, pgVerifyBackup, data); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("pg_verifybackup failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	labelRaw, err := os.ReadFile(filepath.Join(data, "backup_label"))
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	label, err := parsePGBackupLabel(string(labelRaw))
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	manRaw, err := os.ReadFile(filepath.Join(data, "backup_manifest"))
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	walTLI, walStart, walEnd, err := parsePGBackupManifestWAL(manRaw)
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	if walTLI != label.Timeline || walStart != label.StartLSN {
		return storeBaseBackupManifest{}, fmt.Errorf("backup_manifest WAL range (timeline %d from %s) disagrees with backup_label (timeline %d from %s)", walTLI, walStart, label.Timeline, label.StartLSN)
	}
	sysID, segSize, err := pgControlFacts(e.Ctx, bins.PGControlData, data)
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	if sysID != snap.SystemIdentifier || segSize != snap.WALSegmentSize {
		return storeBaseBackupManifest{}, fmt.Errorf("base backup system identifier %s / segment size %d does not match the server's %s / %d", sysID, segSize, snap.SystemIdentifier, snap.WALSegmentSize)
	}
	startSeg := walSegNo(label.StartLSN, segSize)
	stopSeg := startSeg
	if walEnd > label.StartLSN {
		stopSeg = walSegNo(walEnd-1, segSize)
	}
	proof := walRangeCheck{sync: (*os.File).Sync, device: doc.WAL.FailureDomain.ArchiveDev, statusDir: filepath.Join(paths.PGData, "pg_wal", "archive_status"), streamedDir: filepath.Join(data, "pg_wal"), stop: walEnd}
	through, err := waitStoreWALArchived(e.Ctx, paths.ArchiveDir, label.Timeline, startSeg, stopSeg, segSize, sysID, proof, o.Wait)
	if err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("store basebackup: %w", err)
	}

	m := storeBaseBackupManifest{
		Format:                storeBaseBackupFormat,
		ID:                    id,
		InstallationID:        meta.InstallationID,
		SystemIdentifier:      sysID,
		Timeline:              label.Timeline,
		WALSegmentSize:        segSize,
		StartLSN:              label.StartLSN.String(),
		StartWAL:              walSegmentName(label.Timeline, startSeg, segSize),
		CheckpointLSN:         label.CheckpointLSN.String(),
		StopLSN:               walEnd.String(),
		StopWAL:               walSegmentName(label.Timeline, stopSeg, segSize),
		ArchiveDir:            paths.ArchiveDir,
		ArchivedThrough:       through,
		MediaLossProtected:    doc.WAL.MediaLossProtected,
		FailureDomainOverride: doc.WAL.FailureDomain.Override,
		Cluster:               meta,
		DataDir:               storeBaseBackupDataDir,
		Verified:              []string{"pg_basebackup data checksums", "pg_verifybackup", "archived WAL through stop matches streamed WAL; files and archive directory synced"},
		StartedAt:             started,
		CompletedAt:           e.Now().UTC(),
		Path:                  filepath.Join(root, id),
	}
	if doc.Durability != nil {
		m.PGVersionNum = doc.Durability.ServerVersionNum
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return storeBaseBackupManifest{}, err
	}
	if err := writeStorePrivateFile(filepath.Join(stage, storeBaseBackupManifestName), append(raw, '\n')); err != nil {
		return storeBaseBackupManifest{}, err
	}
	if err := fsyncStorePath(stage); err != nil {
		return storeBaseBackupManifest{}, err
	}
	if err := os.Rename(stage, m.Path); err != nil {
		return storeBaseBackupManifest{}, fmt.Errorf("publish base backup: %w", err)
	}
	keep = true
	for _, dir := range []string{root, paths.BackupDir} {
		if err := fsyncStorePath(dir); err != nil {
			return storeBaseBackupManifest{}, err
		}
	}
	return m, nil
}

// ============================================================================
// quartermaster store recover
// ============================================================================

type storeRecoverOptions struct {
	Base           string
	TargetLSN      string
	TargetLatest   bool
	TargetTimeline string
	Into           string
	Drill          bool
	Timeout        time.Duration
}

type storeRecoverDrill struct {
	RecoveredLSN   string  `json:"recovered_lsn"`
	NewTimeline    uint32  `json:"new_timeline"`
	InstallationID string  `json:"installation_id"`
	ReplaySeconds  float64 `json:"replay_seconds"`
	TotalSeconds   float64 `json:"total_seconds"`
}

type storeRecoverResult struct {
	OK                 bool               `json:"ok"`
	Mode               string             `json:"mode"`
	Base               storeBaseBackupRef `json:"base_backup"`
	Target             string             `json:"target"`
	TargetLSN          string             `json:"target_lsn,omitempty"`
	TargetTimeline     string             `json:"target_timeline"`
	RequiredFrom       string             `json:"required_wal_from"`
	RequiredThrough    string             `json:"required_wal_through"`
	ArchivedLSN        string             `json:"archived_lsn"`
	Into               string             `json:"into,omitempty"`
	ArchiveModeOff     bool               `json:"archive_mode_off"`
	ClusterMetaWritten bool               `json:"cluster_meta_written,omitempty"`
	PrepareSeconds     float64            `json:"prepare_seconds"`
	Drill              *storeRecoverDrill `json:"drill,omitempty"`
	Checks             []storeCheckResult `json:"checks"`
	NextSteps          []string           `json:"next_steps,omitempty"`
}

// Verify both the PostgreSQL backup and the fields we use to plan replay.
// pg_verifybackup covers backup_manifest/data, not our adjacent manifest.json.
func verifyStorePhysicalBase(e storeOpsEnv, bins storeBinaries, b storeBaseBackupManifest) error {
	verify, err := findPGBin(e.Platform, "pg_verifybackup", filepath.Dir(bins.Postgres))
	if err != nil {
		return err
	}
	sysID, size, err := pgControlFacts(e.Ctx, bins.PGControlData, b.dataPath())
	if err != nil {
		return err
	}
	if sysID != b.SystemIdentifier || size != b.WALSegmentSize {
		return errors.New("physical base system identifier or segment size differs from manifest")
	}
	if out, err := runPGCmd(e.Ctx, nil, verify, b.dataPath()); err != nil {
		return fmt.Errorf("pg_verifybackup: %v: %s", err, strings.TrimSpace(string(out)))
	}
	raw, err := os.ReadFile(filepath.Join(b.dataPath(), "backup_manifest"))
	if err != nil {
		return err
	}
	tli, start, end, err := parsePGBackupManifestWAL(raw)
	if err != nil {
		return err
	}
	if tli != b.Timeline || start.String() != b.StartLSN || end.String() != b.StopLSN {
		return errors.New("base manifest timeline or WAL range differs from PostgreSQL's verified backup manifest")
	}
	return nil
}

func storeRecoverCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store recover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	var o storeRecoverOptions
	fs.StringVar(&o.Base, "base", "", "base backup id (or directory); default: the newest that fits the target")
	fs.StringVar(&o.TargetLSN, "target-lsn", "", "recover through this LSN (recovery_target_lsn, inclusive)")
	fs.BoolVar(&o.TargetLatest, "target-latest", false, "recover all WAL in the archive")
	fs.StringVar(&o.TargetTimeline, "target-timeline", "latest", "timeline to follow: latest or a number")
	fs.StringVar(&o.Into, "into", "", "absent PGDATA directory to create below the replacement mount")
	fs.BoolVar(&o.Drill, "drill", false, "restore into a private temp dir, run recovery on a private socket, verify and discard")
	fs.DurationVar(&o.Timeout, "timeout", storeRecoverDefaultTimeout, "drill: how long recovery may take")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store recover: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store recover takes no positional arguments, got %q", pos)
	}
	res, err := storeRecover(e, pf, o)
	if *asJSON {
		if err != nil && len(res.Checks) == 0 {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
		} else {
			_ = emitStoreJSON(e.Stdout, res)
		}
		if err != nil || !res.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	failed := writeStoreChecks(e.Stdout, res.Checks)
	if err != nil {
		return err
	}
	if res.Drill == nil {
		where := ""
		if res.Into != "" {
			where = " into " + res.Into
		}
		fmt.Fprintf(e.Stdout, "recovery staged%s (%s); starting the server runs the replay\n", where, storeChecksSummary(res.Checks, failed))
	}
	if res.Drill != nil {
		fmt.Fprintf(e.Stdout, "drill recovered %s on new timeline %d in %.2fs (replay %.2fs)\n", res.Drill.RecoveredLSN, res.Drill.NewTimeline, res.Drill.TotalSeconds, res.Drill.ReplaySeconds)
	}
	for _, s := range res.NextSteps {
		fmt.Fprintln(e.Stdout, "next: "+s)
	}
	return nil
}

// storeRecover restores a base backup and configures PostgreSQL to replay
// archived WAL to the target. Before copying anything it checks that the
// archive holds every segment from the base backup's start through the
// target along the target timeline, and it only ever creates a previously
// absent destination. Without --drill it stops there: starting the server runs the
// recovery. With --drill it runs the recovery itself on a private socket,
// verifies the recovered LSN and identity, and discards the copy.
func storeRecover(e storeOpsEnv, pf storePathFlags, o storeRecoverOptions) (storeRecoverResult, error) {
	e = e.withDefaults()
	began := time.Now()
	res := storeRecoverResult{Mode: "prepare", TargetTimeline: "latest"}
	add := func(name string, ok bool, detail string) {
		res.Checks = append(res.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	fail := func(name string, err error) (storeRecoverResult, error) {
		add(name, false, err.Error())
		return res, err
	}
	if o.Drill {
		res.Mode = "drill"
		if o.Into != "" {
			return res, errors.New("store recover: --drill restores into a private temp dir; drop --into")
		}
	}
	if (o.TargetLSN != "") == o.TargetLatest {
		return res, errors.New("store recover: pass exactly one of --target-lsn LSN or --target-latest")
	}
	var target pgLSN
	if o.TargetLSN != "" {
		l, err := parsePGLSN(o.TargetLSN)
		if err != nil {
			return res, err
		}
		target = l
		res.Target, res.TargetLSN = "lsn", l.String()
	} else {
		res.Target = "latest"
	}
	if o.Timeout <= 0 {
		o.Timeout = storeRecoverDefaultTimeout
	}

	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return fail("binaries", err)
	}
	gzipBin, err := e.Platform.lookPath("gzip")
	if err != nil {
		return fail("binaries", fmt.Errorf("gzip (restore_command): %w", err))
	}
	cpBin, err := e.Platform.lookPath("cp")
	if err != nil {
		return fail("binaries", fmt.Errorf("cp (restore_command): %w", err))
	}
	for _, b := range []string{gzipBin, cpBin} {
		if err := validateStoreWALShellPath("restore_command tool", b); err != nil {
			return fail("binaries", err)
		}
	}
	var walDumpBin string
	if res.Target == "lsn" {
		walDumpBin, err = findPGBin(e.Platform, "pg_waldump", filepath.Dir(bins.Postgres))
		if err != nil {
			return fail("binaries", err)
		}
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return fail("paths", err)
	}
	if paths.ArchiveDir == "" {
		return fail("archive_dir", errors.New("no WAL archive configured: pass --archive-dir (and --backup-dir) if cluster.json was lost with the PGDATA volume"))
	}
	if err := validateStoreWALShellPath("archive dir", paths.ArchiveDir); err != nil {
		return fail("archive_dir", err)
	}
	meta, hasMeta, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil {
		return fail("cluster_meta", err)
	}

	if !hasMeta && o.Base == "" {
		return fail("cluster_meta", errors.New("cluster.json is missing: specify an independently identified --base ID; refusing to guess a cluster from the newest backup"))
	}

	// Choose and verify the base backup.
	var base storeBaseBackupManifest
	if o.Base != "" {
		dir := o.Base
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(paths.BackupDir, storeBaseBackupSubdir, o.Base)
		}
		if base, err = loadStoreBaseBackup(dir); err != nil {
			return fail("base_backup", err)
		}
	} else {
		bases, bad := listStoreBaseBackups(paths.BackupDir)
		for i := len(bases) - 1; i >= 0; i-- {
			b := bases[i]
			if hasMeta && b.InstallationID != meta.InstallationID {
				continue
			}
			if res.Target == "lsn" {
				if stop, _ := parsePGLSN(b.StopLSN); stop > target {
					continue
				}
			}
			base = b
			break
		}
		if base.ID == "" {
			msg := fmt.Sprintf("no base backup in %s fits the target", filepath.Join(paths.BackupDir, storeBaseBackupSubdir))
			if len(bad) > 0 {
				msg += fmt.Sprintf(" (%d unusable, first: %v)", len(bad), bad[0])
			}
			return fail("base_backup", errors.New(msg))
		}
	}
	res.Base = storeBaseBackupRef{ID: base.ID, Path: base.Path, Timeline: base.Timeline, StartLSN: base.StartLSN, StopLSN: base.StopLSN}
	if hasMeta && base.InstallationID != meta.InstallationID {
		return fail("base_backup", fmt.Errorf("base backup %s belongs to installation %s, cluster.json says %s", base.ID, base.InstallationID, meta.InstallationID))
	}
	baseStart, _ := parsePGLSN(base.StartLSN)
	baseStop, _ := parsePGLSN(base.StopLSN)
	segSize := base.WALSegmentSize
	if err := verifyStorePhysicalBase(e, bins, base); err != nil {
		return fail("base_backup", err)
	}
	add("base_backup", true, fmt.Sprintf("%s verified (timeline %d, consistent at %s)", base.ID, base.Timeline, base.StopLSN))

	// Every WAL segment the target needs must be in the archive.
	archive, err := readStoreWALArchive(paths.ArchiveDir)
	if err != nil {
		return fail("required_wal", err)
	}
	var tli uint32
	if o.TargetTimeline != "" && o.TargetTimeline != "latest" {
		n, perr := strconv.ParseUint(o.TargetTimeline, 10, 32)
		if perr != nil || n == 0 {
			return fail("required_wal", fmt.Errorf("--target-timeline %q: want latest or a positive number", o.TargetTimeline))
		}
		tli = uint32(n)
	} else if tli, err = archive.latestTimeline(base.Timeline, baseStart, baseStop); err != nil {
		return fail("required_wal", err)
	}
	res.TargetTimeline = strconv.FormatUint(uint64(tli), 10) // pin the branch we checked
	path, err := archive.timelinePath(tli)
	if err != nil {
		return fail("required_wal", err)
	}
	if !walTimelineHolds(path, base.Timeline, baseStart, baseStop) {
		return fail("required_wal", fmt.Errorf("timeline %d does not descend from base backup %s (timeline %d, %s..%s); pass --target-timeline %d or another base backup", tli, base.ID, base.Timeline, base.StartLSN, base.StopLSN, base.Timeline))
	}
	startSeg := walSegNo(baseStart, segSize)
	last, ok, missing := archive.archivedThrough(path, startSeg, segSize)
	res.RequiredFrom = walSegmentName(walTimelineForSegment(path, startSeg, segSize), startSeg, segSize)
	if ok {
		res.ArchivedLSN = walSegStart(last+1, segSize).String()
	}
	needSeg := walSegNo(baseStop, segSize)
	if baseStop > baseStart {
		needSeg = walSegNo(baseStop-1, segSize)
	}
	var straddled bool
	verifyCache := newWALVerifyCache()
	if res.Target == "lsn" {
		if needSeg, err = exactWALTargetSegment(baseStop, target, segSize); err != nil {
			return fail("base_backup", err)
		}
		if ok && last >= needSeg {
			if err := archive.verifySegments(e.Ctx, path, startSeg, needSeg, segSize, base.SystemIdentifier, walRangeCheck{cache: verifyCache}); err != nil {
				return fail("required_wal", err)
			}
			resolvedNeed, isStraddled, rerr := archive.resolveExactWALTarget(e.Ctx, walDumpBin, path, target, last, segSize, verifyCache)
			if rerr != nil {
				return fail("required_wal", rerr)
			}
			needSeg, straddled = resolvedNeed, isStraddled
		}
	} else if ok {
		if archive.hasLaterSegment(path, last, segSize) {
			return fail("required_wal", fmt.Errorf("archive contains WAL after missing segment %s; refusing a partial latest restore", missing))
		}
		needSeg = max(needSeg, last)
	}
	res.RequiredThrough = walSegmentName(walTimelineForSegment(path, needSeg, segSize), needSeg, segSize)
	if !ok || last < needSeg {
		got := "nothing"
		if ok {
			got = "up to " + res.ArchivedLSN
		}
		hint := ""
		if res.Target == "lsn" && ok {
			if straddled {
				hint = "; the record at the target straddles into the next, unarchived segment: use --target-latest to recover everything archived, or archive the next segment first"
			} else if target == walSegStart(last+1, segSize) {
				// Recovery stops at an LSN only after reading the record that
				// starts there, which is in the next, unarchived segment.
				hint = "; the target is exactly the archived frontier and recovery to an LSN must read the record after it: use --target-latest to recover everything archived, or archive the next segment first"
			}
		}
		return fail("required_wal", fmt.Errorf("the archive holds %s from %s; recovery to the target needs %s through %s, and %s is missing: refusing to restore a point that is not covered%s", got, res.RequiredFrom, res.RequiredFrom, res.RequiredThrough, missing, hint))
	}
	if err := archive.verifySegments(e.Ctx, path, startSeg, needSeg, segSize, base.SystemIdentifier, walRangeCheck{cache: verifyCache}); err != nil {
		return fail("required_wal", err)
	}
	add("required_wal", true, fmt.Sprintf("%s through %s verified along timeline %d (archived frontier %s)", res.RequiredFrom, res.RequiredThrough, tli, res.ArchivedLSN))

	// Where to restore.
	uid := e.Platform.getuid()
	var tmpRoot string
	keepDrill := false
	into := o.Into
	if o.Drill {
		if tmpRoot, err = mkShortTempDir("qmd", storeDefaultPort); err != nil {
			return fail("into", err)
		}
		defer func() {
			if !keepDrill {
				_ = os.RemoveAll(tmpRoot)
			}
		}()
		into = filepath.Join(tmpRoot, "d")
	} else if into == "" {
		into = paths.PGData
	}
	if into, err = absStorePath(into); err != nil {
		return fail("into", err)
	}
	res.Into = into
	if storePathWithin(into, paths.BackupDir) || storePathWithin(into, base.Path) || storePathWithin(into, paths.ArchiveDir) {
		return fail("into", errors.New("restore destination must be outside the base backup and WAL archive"))
	}
	intoIsStore := evalSymlinksOrClean(into) == evalSymlinksOrClean(paths.PGData)
	if err := requireAbsentRestoreDest(into); err != nil {
		return fail("into", err)
	}
	// A restore anywhere but the store's own PGDATA must not push a new
	// timeline into the archive the store depends on.
	res.ArchiveModeOff = o.Drill || !intoIsStore

	restoreCmd := storeWALRestoreCommand(paths.ArchiveDir, gzipBin, cpBin)
	var required strings.Builder
	for n := startSeg; n <= needSeg; n++ {
		fmt.Fprintln(&required, walSegmentName(walTimelineForSegment(path, n, segSize), n, segSize))
	}
	for _, t := range path {
		if t.TLI != 1 {
			fmt.Fprintln(&required, walHistoryFileName(t.TLI))
		}
	}
	if err := storeRecoverLayDown(base, into, uid, storeRecoverAutoConf(base, res, restoreCmd, e.Now().UTC()), required.String()); err != nil {
		return fail("restore", err)
	}
	add("restore", true, fmt.Sprintf("base backup %s restored into %s with recovery.signal", base.ID, into))

	if intoIsStore && !hasMeta && !o.Drill {
		// cluster.json was lost with the volume: put back the one recorded in
		// the base backup so `store init` re-renders the configs for it.
		m := base.Cluster
		m.PGData = into
		if m.WALArchive != nil {
			w := *m.WALArchive
			w.ArchiveDir, w.BackupDir = paths.ArchiveDir, paths.BackupDir
			m.WALArchive = &w
		}
		if err := ensureStorePrivateDir(paths.ConfigDir, uid); err != nil {
			return fail("cluster_meta", err)
		}
		raw, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return fail("cluster_meta", err)
		}
		if err := writeStorePrivateFile(paths.ClusterMetaPath(), append(raw, '\n')); err != nil {
			return fail("cluster_meta", err)
		}
		res.ClusterMetaWritten = true
		add("cluster_meta", true, fmt.Sprintf("restored %s from base backup %s", paths.ClusterMetaPath(), base.ID))
	}
	res.PrepareSeconds = time.Since(began).Seconds()

	if !o.Drill {
		res.OK = true
		res.NextSteps = storeRecoverNextSteps(res, intoIsStore)
		return res, nil
	}

	drill, err := storeRecoverRunDrill(e.Ctx, bins, paths, tmpRoot, into, base, res, segSize, o.Timeout)
	if err != nil {
		keepDrill = errors.Is(err, errDrillShutdownUncertain)
		return fail("drill", err)
	}
	drill.TotalSeconds = time.Since(began).Seconds()
	res.Drill = &drill
	add("drill", true, fmt.Sprintf("recovered through %s, promoted to timeline %d, identity %s", drill.RecoveredLSN, drill.NewTimeline, drill.InstallationID))
	res.OK = true
	return res, nil
}

func storeRecoverAutoConf(base storeBaseBackupManifest, res storeRecoverResult, restoreCmd string, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n# Added by `quartermaster store recover` at %s: base backup %s, target %s.\n", now.Format(time.RFC3339), base.ID, res.Target)
	b.WriteString("# Once recovery has finished, remove these with ALTER SYSTEM RESET.\n")
	fmt.Fprintf(&b, "restore_command = %s\n", pgConfQuote(restoreCmd))
	// Set every target parameter: the base backup carries the cluster's own
	// postgresql.auto.conf, and a target left there by an earlier recovery
	// would otherwise stop this one early. The last setting in a file wins.
	b.WriteString("recovery_target = ''\n")
	b.WriteString("recovery_target_name = ''\n")
	b.WriteString("recovery_target_time = ''\n")
	b.WriteString("recovery_target_xid = ''\n")
	if res.Target == "lsn" {
		fmt.Fprintf(&b, "recovery_target_lsn = %s\n", pgConfQuote(res.TargetLSN))
	} else {
		b.WriteString("recovery_target_lsn = ''\n")
	}
	b.WriteString("recovery_target_inclusive = on\n")
	b.WriteString("recovery_target_action = 'promote'\n")
	fmt.Fprintf(&b, "recovery_target_timeline = %s\n", pgConfQuote(res.TargetTimeline))
	if res.ArchiveModeOff {
		b.WriteString("archive_mode = off\n")
	}
	return b.String()
}

// storeRecoverLayDown copies the base backup into a staging sibling of into,
// fsyncing every file, adds recovery.signal and the recovery settings, and
// renames it into place, so into is either absent/empty or complete.
func storeRecoverLayDown(base storeBaseBackupManifest, into string, uid int, autoConf, required string) error {
	parent := filepath.Dir(into)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	suffix, err := storeRandSuffix()
	if err != nil {
		return err
	}
	stage := filepath.Join(parent, fmt.Sprintf(".%s-recover-%s", filepath.Base(into), suffix))
	if err := copyStoreTree(base.dataPath(), stage); err != nil {
		_ = os.RemoveAll(stage)
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := writeStorePrivateFile(filepath.Join(stage, "qm-required-wal"), []byte(required)); err != nil {
		return err
	}
	if err := writeStorePrivateFile(filepath.Join(stage, "recovery.signal"), nil); err != nil {
		return err
	}
	autoPath := filepath.Join(stage, "postgresql.auto.conf")
	existing, err := os.ReadFile(autoPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeStorePrivateFile(autoPath, append(existing, autoConf...)); err != nil {
		return err
	}
	if err := checkStorePrivateDir(stage, uid); err != nil {
		return err
	}
	if err := requireAbsentRestoreDest(into); err != nil {
		return err
	}
	if err := os.Rename(stage, into); err != nil {
		return err
	}
	cleanup = false
	return fsyncStorePath(parent)
}

// copyStoreTree copies a base backup's data directory: directories 0700,
// regular files with their mode, every file and directory fsynced. Symlinks
// (tablespaces) are refused: the store keeps everything in PGDATA.
func copyStoreTree(src, dst string) error {
	var dirs []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if err := os.Mkdir(target, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, target)
			return os.Chmod(target, 0o700)
		case info.Mode().IsRegular():
			return copyStoreFile(p, target, info.Mode().Perm()&0o600)
		default:
			return fmt.Errorf("base backup entry %s is not a regular file or directory (tablespaces are not supported)", p)
		}
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := fsyncStorePath(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func copyStoreFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if perm == 0 {
		perm = 0o600
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func storeRecoverNextSteps(res storeRecoverResult, intoIsStore bool) []string {
	var steps []string
	if intoIsStore {
		steps = append(steps,
			"run `quartermaster store init` with the same path flags to (re)write the managed configs (it keeps the restored PGDATA)",
			"start PostgreSQL (`systemctl --user start "+storePostgresService+"` or `quartermaster store serve`); it replays archived WAL and promotes",
			"wait until `SELECT pg_is_in_recovery()` is false, then check `store doctor --require-wal-archive`",
			"keep writers fenced until the restored state is verified, then take a fresh `store basebackup` on the new timeline",
			"remove the recovery settings: ALTER SYSTEM RESET for restore_command and each recovery_target* setting",
		)
	} else {
		steps = append(steps,
			fmt.Sprintf("start a server on %s with a private socket to run the recovery; archive_mode=off keeps its new timeline out of the store's archive", res.Into),
		)
	}
	return steps
}

// storeRecoverRunDrill starts the restored copy on a private socket, waits
// for recovery to reach the target and promote, and checks the recovered
// LSN (from the new timeline's history file) and the store identity.
func storeRecoverRunDrill(ctx context.Context, bins storeBinaries, paths storePaths, tmpRoot, data string, base storeBaseBackupManifest, res storeRecoverResult, segSize int64, timeout time.Duration) (d storeRecoverDrill, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sock := filepath.Join(tmpRoot, "s")
	if err := os.MkdirAll(sock, 0o700); err != nil {
		return d, err
	}
	logPath := filepath.Join(tmpRoot, "recover.log")
	// hot_standby=off: no connections until recovery has promoted, and no
	// hot-standby parameter floors (max_connections etc.) from the primary.
	cmd := exec.Command(bins.Postgres, "-D", data, "-c", "listen_addresses=", "-c", "unix_socket_directories="+sock,
		"-c", "unix_socket_permissions=0700", "-c", "port="+strconv.Itoa(storeDefaultPort), "-c", "shared_buffers=32MB", "-c", "hot_standby=off", "-c", "archive_mode=off")
	cmd.Env = scrubPGEnv(os.Environ())
	replayStart := time.Now()
	logTail := func() string {
		raw, _ := os.ReadFile(logPath)
		lines := nonEmptyLines(string(raw))
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		return strings.Join(lines, "\n")
	}
	// Run postgres in the foreground: pg_ctl -w may time out leaving an
	// untracked postmaster still starting. From Start to Wait we own exactly
	// one child. Never clean its directory on uncertain/abnormal shutdown.
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return d, err
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return d, fmt.Errorf("start recovery: %w", err)
	}
	_ = logFile.Close()
	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()
	defer func() {
		stopErr := stopStoreDrill(exited, cmd.Process.Signal, func() error { return waitErr }, storeDrillFastShutdownTimeout, storeDrillQuitShutdownTimeout)
		if stopErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("%w: keeping %s for inspection: %v", errDrillShutdownUncertain, tmpRoot, stopErr))
		}
	}()
	psql := func(db, sql string) (string, error) {
		out, stderr, err := runPGCmdSplit(ctx, nil, "", bins.PSQL, "-h", sock, "-p", strconv.Itoa(storeDefaultPort), "-d", db, "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql)
		if err != nil {
			return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr))
		}
		return strings.TrimSpace(out), nil
	}
	for {
		v, err := psql("postgres", "SELECT pg_is_in_recovery()")
		if err == nil && v == "f" {
			break
		}
		select {
		case <-exited:
			return d, fmt.Errorf("postmaster exited before recovery completed: %v\n%s", waitErr, logTail())
		case <-ctx.Done():
			return d, fmt.Errorf("recovery did not finish: %w\n%s", ctx.Err(), logTail())
		case <-time.After(100 * time.Millisecond):
		}
	}
	d.ReplaySeconds = time.Since(replayStart).Seconds()
	walFile, err := psql("postgres", "SELECT pg_walfile_name(pg_current_wal_lsn())")
	if err != nil || len(walFile) < 8 {
		return d, fmt.Errorf("read new timeline: %v", err)
	}
	newTLI, err := strconv.ParseUint(walFile[:8], 16, 32)
	if err != nil {
		return d, err
	}
	d.NewTimeline = uint32(newTLI)
	histRaw, err := os.ReadFile(filepath.Join(data, "pg_wal", walHistoryFileName(d.NewTimeline)))
	if err != nil {
		return d, fmt.Errorf("read the new timeline's history: %w", err)
	}
	hist, err := parseWALHistory(d.NewTimeline, string(histRaw))
	if err != nil || len(hist) < 2 {
		return d, fmt.Errorf("parse the new timeline's history: %v", err)
	}
	recovered := hist[len(hist)-2].End
	d.RecoveredLSN = recovered.String()
	switch res.Target {
	case "lsn":
		target, _ := parsePGLSN(res.TargetLSN)
		if recovered < target {
			return d, fmt.Errorf("recovery ended at %s, before the target %s", recovered, target)
		}
	default:
		archived, _ := parsePGLSN(res.ArchivedLSN)
		if recovered+pgLSN(segSize) <= archived {
			return d, fmt.Errorf("recovery ended at %s, before the last archived segment (archived frontier %s): restore_command stopped early", recovered, archived)
		}
	}
	id, err := psql(paths.Database, "SELECT COALESCE(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = current_database()")
	if err != nil {
		return d, fmt.Errorf("read identity marker: %v", err)
	}
	d.InstallationID = strings.TrimPrefix(id, storeIdentityCommentPrefix)
	if d.InstallationID != base.InstallationID {
		return d, fmt.Errorf("recovered database marker %q, want installation %s", id, base.InstallationID)
	}
	return d, nil
}

var (
	errDrillShutdownUncertain     = errors.New("could not confirm clean drill shutdown")
	storeDrillFastShutdownTimeout = 30 * time.Second
	storeDrillQuitShutdownTimeout = 10 * time.Second
)

// An open exit channel means postgres has not yet been reaped. Wait even
// if SIGINT reports that the process has already exited. If fast shutdown
// (SIGINT) times out, escalate to immediate shutdown (SIGQUIT) so no live
// postmaster is left behind, while still returning an error so the caller
// preserves the drill directory for inspection.
func stopStoreDrill(exited <-chan struct{}, signal func(os.Signal) error, waitResult func() error, fastTimeout, quitTimeout time.Duration) error {
	select {
	case <-exited:
		return waitResult()
	default:
	}
	intErr := signal(os.Interrupt)
	if errors.Is(intErr, os.ErrProcessDone) {
		intErr = nil
	}
	select {
	case <-exited:
		return errors.Join(intErr, waitResult())
	case <-time.After(fastTimeout):
	}
	quitErr := signal(syscall.SIGQUIT)
	if errors.Is(quitErr, os.ErrProcessDone) {
		quitErr = nil
	}
	select {
	case <-exited:
		return errors.Join(intErr, quitErr, waitResult(), errors.New("postmaster fast shutdown (SIGINT) timed out; escalated to SIGQUIT"))
	case <-time.After(quitTimeout):
		return errors.Join(intErr, quitErr, errors.New("postmaster exit not confirmed after SIGINT and SIGQUIT"))
	}
}

func requireAbsentRestoreDest(into string) error {
	_, err := os.Lstat(into)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s already exists: choose an absent PGDATA subdirectory below the replacement mount, not the mount point or an existing directory", into)
}
