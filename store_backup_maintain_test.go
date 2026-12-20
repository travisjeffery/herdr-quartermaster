package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The scratch store these tests share: real directories, real manifests
// and a real archive listing, with only the server-touching seams
// (taking a base, verifying one with pg_verifybackup, running the
// drill) replaced. The deletion paths run for real, because they're
// the part that has to be right.

var maintainNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

type scratchBackupStore struct {
	paths  storePaths
	env    storeOpsEnv
	health string
	taken  []string
}

func newScratchBackupStore(t *testing.T) *scratchBackupStore {
	t.Helper()
	root := t.TempDir()
	s := &scratchBackupStore{health: filepath.Join(root, "health")}
	s.paths = storePaths{
		DataDir:    filepath.Join(root, "pg"),
		PGData:     filepath.Join(root, "pg", "pg18"),
		BackupDir:  filepath.Join(root, "backups"),
		ConfigDir:  filepath.Join(root, "config"),
		SocketDir:  filepath.Join(root, "sock"),
		Database:   "quartermaster",
		Port:       5432,
		ArchiveDir: filepath.Join(root, "wal"),
	}
	for _, d := range []string{s.paths.BackupDir, filepath.Join(s.paths.BackupDir, "base"), s.paths.ConfigDir, s.paths.ArchiveDir, s.health} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	meta := storeClusterMeta{Version: 1, InstallationID: "qm-test", Database: "quartermaster"}
	raw, _ := json.Marshal(meta)
	if err := os.WriteFile(s.paths.ClusterMetaPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.env = storeOpsEnv{
		Now:               func() time.Time { return maintainNow },
		RecordSourceOK:    func(string, time.Time) error { return nil },
		RecordSourceError: func(string, error, time.Time, bool) error { return nil },
		backupVerifyBase: func(storeOpsEnv, storeBinaries, storeBaseBackupManifest) error {
			return nil
		},
		backupHealthDirOverride: s.health,
	}
	return s
}

// base writes a valid base backup that completed age ago and starts at
// segno on timeline tli.
func (s *scratchBackupStore) base(t *testing.T, id string, age time.Duration, tli uint32, segno uint64) storeBaseBackupManifest {
	t.Helper()
	dir := filepath.Join(s.paths.BackupDir, "base", id)
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := walSegStart(segno, testSegSize) + 0x28
	m := storeBaseBackupManifest{
		Format: storeBaseBackupFormat, ID: id, InstallationID: "qm-test",
		SystemIdentifier: "7612345678901234567", Timeline: tli, WALSegmentSize: testSegSize,
		StartLSN: start.String(), StopLSN: (start + 0x100).String(),
		Cluster: storeClusterMeta{InstallationID: "qm-test"}, DataDir: "data",
		StartedAt: maintainNow.Add(-age), CompletedAt: maintainNow.Add(-age), Path: dir,
	}
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func (s *scratchBackupStore) wal(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(s.paths.ArchiveDir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func (s *scratchBackupStore) segments(t *testing.T, tli uint32, from, to uint64) {
	t.Helper()
	for n := from; n <= to; n++ {
		s.wal(t, walSegmentName(tli, n, testSegSize)+".gz")
	}
}

func (s *scratchBackupStore) history(t *testing.T, tli uint32, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.paths.ArchiveDir, walHistoryFileName(tli)), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *scratchBackupStore) archiveNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(s.paths.ArchiveDir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	slices.Sort(out)
	return out
}

func (s *scratchBackupStore) baseNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.paths.BackupDir, "base"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out
}

func (s *scratchBackupStore) maintain(t *testing.T, dry bool) (storeBackupMaintainResult, error) {
	t.Helper()
	return storeBackupMaintainAt(s.env, storePathFlags{}, s.paths, storeBinaries{},
		storeBackupMaintainOptions{DryRun: dry, RecordHealth: true})
}

// takeBaseAt installs a fake base backup that lands at segno now.
func (s *scratchBackupStore) takeBaseAt(t *testing.T, id string, tli uint32, segno uint64) {
	s.env.backupTakeBase = func(storeOpsEnv, storePathFlags, storeBaseBackupOptions) (storeBaseBackupManifest, error) {
		s.taken = append(s.taken, id)
		return s.base(t, id, 0, tli, segno), nil
	}
}

func day(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

func TestStoreBaseExpiryAnchorFloorAndStaleBlock(t *testing.T) {
	mk := func(id string, age time.Duration) storeBaseBackupManifest {
		return storeBaseBackupManifest{ID: id, Path: "/x/" + id, CompletedAt: maintainNow.Add(-age)}
	}
	var bases []storeBaseBackupManifest
	for d := 40; d >= 0; d-- {
		bases = append(bases, mk(fmt.Sprintf("base-%02dd", d), day(d)))
	}
	keep, expire, blocked := planStoreBaseExpiry(bases, maintainNow, defaultStoreBackupPolicy)
	if blocked != "" {
		t.Fatalf("blocked: %s", blocked)
	}
	// 30 days of bases, plus the anchor just before the cutoff. The
	// base from exactly 30 days ago is that anchor: a recovery to 30
	// days ago needs a base consistent at or before its target.
	if len(keep) != 31 || keep[0].ID != "base-30d" {
		t.Fatalf("keep = %d bases from %s, want 31 from base-30d", len(keep), keep[0].ID)
	}
	if len(expire) != 10 || expire[len(expire)-1].ID != "base-31d" {
		t.Fatalf("expire = %v", expire)
	}

	// The floor: a handful of ancient bases and one fresh one keep the
	// newest seven, whatever the age rule says.
	few := []storeBaseBackupManifest{mk("fresh", time.Hour)}
	for i := 0; i < 9; i++ {
		few = append(few, mk(fmt.Sprintf("old-%d", i), day(60+i*10)))
	}
	keep, expire, _ = planStoreBaseExpiry(few, maintainNow, defaultStoreBackupPolicy)
	if len(keep) != 7 || len(expire) != 3 {
		t.Fatalf("floor keep=%d expire=%d, want 7/3", len(keep), len(expire))
	}
	for _, b := range expire {
		if b.ID == "fresh" {
			t.Fatal("the newest base expired")
		}
	}

	// A stale newest blocks expiry entirely. This is the machine that
	// was off or failing for weeks: its last recovery points aren't
	// deleted to satisfy an age rule.
	stale := []storeBaseBackupManifest{mk("newest", day(20)), mk("older", day(90)), mk("oldest", day(120))}
	keep, expire, blocked = planStoreBaseExpiry(stale, maintainNow, defaultStoreBackupPolicy)
	if len(expire) != 0 || len(keep) != 3 || !strings.Contains(blocked, "fresh base backups") {
		t.Fatalf("stale keep=%d expire=%v blocked=%q", len(keep), expire, blocked)
	}

	// A clock in the future blocks it too, and so does a base with no
	// completion time.
	if _, expire, blocked := planStoreBaseExpiry([]storeBaseBackupManifest{mk("future", -day(2)), mk("old", day(90))}, maintainNow, defaultStoreBackupPolicy); len(expire) != 0 || blocked == "" {
		t.Fatalf("future clock expired %v (%q)", expire, blocked)
	}
	undated := mk("undated", day(90))
	undated.CompletedAt = time.Time{}
	if _, expire, blocked := planStoreBaseExpiry([]storeBaseBackupManifest{mk("fresh", time.Hour), undated}, maintainNow, defaultStoreBackupPolicy); len(expire) != 0 || blocked == "" {
		t.Fatalf("undated base expired %v (%q)", expire, blocked)
	}
}

func TestStoreBasesByAgeAfterPointInTimeRecovery(t *testing.T) {
	// After a PITR the newest base is on timeline 2 at an earlier LSN.
	// LSN order would call it the oldest and expire it first.
	old := storeBaseBackupManifest{ID: "old", Timeline: 1, StartLSN: "0/64000028", CompletedAt: maintainNow.Add(-day(3))}
	new := storeBaseBackupManifest{ID: "new", Timeline: 2, StartLSN: "0/14000028", CompletedAt: maintainNow.Add(-time.Hour)}
	byAge := storeBasesByAge([]storeBaseBackupManifest{new, old})
	if byAge[0].ID != "old" || byAge[1].ID != "new" {
		t.Fatalf("by age = %s, %s", byAge[0].ID, byAge[1].ID)
	}
	if storeBaseDue([]storeBaseBackupManifest{new, old}, maintainNow, defaultStoreBackupPolicy) {
		t.Fatal("a base taken an hour ago counted as due")
	}
}

func TestStoreWALPruneBoundaryAndHeldFiles(t *testing.T) {
	s := newScratchBackupStore(t)
	base := s.base(t, "base-a", time.Hour, 1, 10)
	s.segments(t, 1, 7, 14)
	s.wal(t,
		walSegmentName(1, 9, testSegSize)+".00000028.backup",  // follows its segment, below the floor
		walSegmentName(1, 10, testSegSize)+".00000028.backup", // the retained base's own
		walSegmentName(1, 6, testSegSize)+".partial.gz",
		"README-operator-notes",
		"0000000100000000000001FF.gz", // 0x1FF doesn't exist at 16MB segments
	)
	archive, err := readStoreWALArchive(s.paths.ArchiveDir)
	if err != nil {
		t.Fatal(err)
	}
	// The archiver does not stop for maintenance: a segment that lands
	// between the listing and the scan is not an unknown file, and it
	// should not earn a digest warning.
	s.segments(t, 1, 15, 15)
	entries, _ := os.ReadDir(s.paths.ArchiveDir)
	prune, held, floors, err := planStoreWALPrune(archive, entries, []storeBaseBackupManifest{base})
	if err != nil {
		t.Fatal(err)
	}
	// Strictly below the first required segment, and the boundary
	// segment itself stays.
	want := []string{
		walSegmentName(1, 6, testSegSize) + ".partial.gz",
		walSegmentName(1, 7, testSegSize) + ".gz",
		walSegmentName(1, 8, testSegSize) + ".gz",
		walSegmentName(1, 9, testSegSize) + ".00000028.backup",
		walSegmentName(1, 9, testSegSize) + ".gz",
	}
	slices.Sort(want)
	if !slices.Equal(prune, want) {
		t.Fatalf("prune = %v, want %v", prune, want)
	}
	if len(floors) != 1 || floors[0].FirstRequired != walSegmentName(1, 10, testSegSize) {
		t.Fatalf("floors = %+v", floors)
	}
	if len(held) != 2 {
		t.Fatalf("held = %+v, want the operator file and the unparseable segment", held)
	}
}

func TestStoreWALPruneTimelineForks(t *testing.T) {
	// Timeline 2 forked from 1 in segment 20 and is the live branch.
	// Timeline 3 is an abandoned PITR that forked in segment 5, before
	// the retained base. Timeline 4 lost its history file.
	build := func(t *testing.T) *scratchBackupStore {
		s := newScratchBackupStore(t)
		s.history(t, 2, "1\t0/14000000\tpromoted\n")
		s.history(t, 3, "1\t0/5000000\tabandoned\n")
		s.segments(t, 1, 7, 25)
		s.segments(t, 2, 19, 26)
		s.segments(t, 3, 5, 9)
		s.segments(t, 4, 12, 13)
		return s
	}
	plan := func(t *testing.T, s *scratchBackupStore, retained ...storeBaseBackupManifest) ([]string, []storeBackupHeld) {
		t.Helper()
		archive, err := readStoreWALArchive(s.paths.ArchiveDir)
		if err != nil {
			t.Fatal(err)
		}
		entries, _ := os.ReadDir(s.paths.ArchiveDir)
		prune, held, _, err := planStoreWALPrune(archive, entries, retained)
		if err != nil {
			t.Fatal(err)
		}
		return prune, held
	}
	has := func(list []string, name string) bool { return slices.Contains(list, name) }
	seg := func(tli uint32, n uint64) string { return walSegmentName(tli, n, testSegSize) + ".gz" }

	t.Run("base before the fork", func(t *testing.T) {
		s := build(t)
		base := s.base(t, "base-a", time.Hour, 1, 10)
		prune, held := plan(t, s, base)
		// Recovery can follow timeline 1 or 2 from this base, so both
		// branches keep everything from their floor: 1 from segment 10,
		// 2 from the segment it began in.
		for _, name := range []string{seg(1, 7), seg(1, 9), seg(2, 19)} {
			if !has(prune, name) {
				t.Errorf("%s should prune", name)
			}
		}
		for _, name := range []string{seg(1, 10), seg(1, 25), seg(2, 20), seg(2, 26), "00000002.history", "00000003.history"} {
			if has(prune, name) {
				t.Errorf("%s must stay", name)
			}
		}
		// The abandoned branch forked before the base, so no recovery
		// from it can read timeline 3 at all.
		for n := uint64(5); n <= 9; n++ {
			if !has(prune, seg(3, n)) {
				t.Errorf("%s should prune", seg(3, n))
			}
		}
		// The branch without history proves nothing, so it stays, held.
		if has(prune, seg(4, 12)) || has(prune, seg(4, 13)) {
			t.Fatal("a timeline with no history file was pruned")
		}
		if len(held) != 2 || !strings.Contains(held[0].Reason, "history") {
			t.Fatalf("held = %+v", held)
		}
	})

	t.Run("base after the fork", func(t *testing.T) {
		s := build(t)
		base := s.base(t, "base-b", time.Hour, 2, 22)
		prune, _ := plan(t, s, base)
		// Recovery starts in timeline 2's copy of segment 22. Timeline 1
		// holds no retained base any more, so all of it goes, while its
		// history files stay for the timeline math.
		if !has(prune, seg(1, 25)) || !has(prune, seg(2, 21)) {
			t.Fatalf("prune = %v", prune)
		}
		if has(prune, seg(2, 22)) || has(prune, "00000002.history") {
			t.Fatalf("prune took a needed file: %v", prune)
		}
	})

	t.Run("broken recovery point stops the plan", func(t *testing.T) {
		s := build(t)
		base := s.base(t, "base-c", time.Hour, 1, 10)
		if err := os.Remove(filepath.Join(s.paths.ArchiveDir, seg(1, 10))); err != nil {
			t.Fatal(err)
		}
		archive, _ := readStoreWALArchive(s.paths.ArchiveDir)
		entries, _ := os.ReadDir(s.paths.ArchiveDir)
		if _, _, _, err := planStoreWALPrune(archive, entries, []storeBaseBackupManifest{base}); err == nil {
			t.Fatal("pruning planned around a base whose first segment is missing")
		}
	})
}

func TestStoreBackupMaintainScratchArchive(t *testing.T) {
	s := newScratchBackupStore(t)
	// A base a day for 40 days, ten segments a day, plus WAL from
	// before the first base.
	for d := 40; d >= 0; d-- {
		s.base(t, fmt.Sprintf("qm-base-%02dd", d), day(d)+time.Hour, 1, uint64((40-d)*10+10))
	}
	s.segments(t, 1, 1, 430)

	dry, err := s.maintain(t, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.BaseDue || len(dry.ExpiredBases) != 10 || dry.PrunedWALCount != 109 {
		t.Fatalf("dry = due %v, %d expired, %d pruned; want no base due, 10 and 109 (segments 1-109, below the anchor at 110)", dry.BaseDue, len(dry.ExpiredBases), dry.PrunedWALCount)
	}
	if len(s.baseNames(t)) != 41 || len(s.archiveNames(t)) != 430 {
		t.Fatal("the dry run changed something")
	}
	if _, ok := loadStoreBackupMaintainHealth(s.health); ok {
		t.Fatal("the dry run recorded health")
	}

	res, err := s.maintain(t, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.ExpiredBases, dry.ExpiredBases) || !slices.Equal(res.PrunedWAL, dry.PrunedWAL) {
		t.Fatal("the real run deleted something other than what the dry run printed")
	}
	if res.Bases != 31 || len(s.baseNames(t)) != 31 {
		t.Fatalf("bases after = %d/%d", res.Bases, len(s.baseNames(t)))
	}
	names := s.archiveNames(t)
	if names[0] != walSegmentName(1, 110, testSegSize)+".gz" {
		t.Fatalf("the archive now starts at %s, want the anchor base's first segment", names[0])
	}
	h, ok := loadStoreBackupMaintainHealth(s.health)
	if !ok || h.Error != "" || h.Bases != 31 || h.PrunedWALCount != 109 {
		t.Fatalf("health = %+v", h)
	}
	// A second run the same day has nothing to do, which is what makes
	// a four-times-a-day wakeup harmless.
	again, err := s.maintain(t, false)
	if err != nil || again.BaseDue || len(again.ExpiredBases) != 0 || again.PrunedWALCount != 0 {
		t.Fatalf("second run = %+v, %v", again, err)
	}
}

func TestStoreBackupMaintainSelfHealsAfterAMissedWeek(t *testing.T) {
	s := newScratchBackupStore(t)
	for d := 40; d >= 8; d-- {
		s.base(t, fmt.Sprintf("qm-base-%02dd", d), day(d), 1, uint64((40-d)*10+10))
	}
	s.segments(t, 1, 1, 430)
	s.takeBaseAt(t, "qm-base-fresh", 1, 425)

	// The dry run plans against the base the real run would take, so
	// what it prints is what goes.
	dry, err := s.maintain(t, true)
	if err != nil || !dry.BaseDue {
		t.Fatalf("dry = %+v, %v", dry, err)
	}
	res, err := s.maintain(t, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.taken) != 1 || res.BaseTaken != "qm-base-fresh" {
		t.Fatalf("taken = %v; a missed week should take exactly one base, not seven", s.taken)
	}
	if !slices.Equal(res.ExpiredBases, dry.ExpiredBases) || !slices.Equal(res.PrunedWAL, dry.PrunedWAL) {
		t.Fatalf("dry printed %v/%d, real deleted %v/%d", dry.ExpiredBases, dry.PrunedWALCount, res.ExpiredBases, res.PrunedWALCount)
	}
	// The gap costs coverage, not safety: the anchor before the cutoff
	// is still there, so the window's oldest day still recovers.
	if res.OldestBase != "qm-base-30d" {
		t.Fatalf("oldest retained = %s", res.OldestBase)
	}
}

func TestStoreBackupMaintainFailuresDeleteNothing(t *testing.T) {
	build := func(t *testing.T) *scratchBackupStore {
		s := newScratchBackupStore(t)
		for d := 40; d >= 0; d-- {
			s.base(t, fmt.Sprintf("qm-base-%02dd", d), day(d)+time.Hour, 1, uint64((40-d)*10+10))
		}
		s.segments(t, 1, 1, 430)
		return s
	}
	unchanged := func(t *testing.T, s *scratchBackupStore) {
		t.Helper()
		if len(s.baseNames(t)) != 41 || len(s.archiveNames(t)) != 430 {
			t.Fatalf("a failed run deleted something: %d bases, %d WAL", len(s.baseNames(t)), len(s.archiveNames(t)))
		}
		if h, ok := loadStoreBackupMaintainHealth(s.health); !ok || h.Error == "" {
			t.Fatal("the failure wasn't recorded where the digest can read it")
		}
	}

	t.Run("base backup fails", func(t *testing.T) {
		s := build(t)
		// Make a base due by aging the newest out of the window's front.
		if err := os.RemoveAll(filepath.Join(s.paths.BackupDir, "base", "qm-base-00d")); err != nil {
			t.Fatal(err)
		}
		s.base(t, "qm-base-00d", day(3), 1, 410)
		s.env.backupTakeBase = func(storeOpsEnv, storePathFlags, storeBaseBackupOptions) (storeBaseBackupManifest, error) {
			return storeBaseBackupManifest{}, errors.New("pg_basebackup: connection refused")
		}
		if _, err := s.maintain(t, false); err == nil {
			t.Fatal("maintenance succeeded without a base backup")
		}
		unchanged(t, s)
	})

	t.Run("newest base doesn't verify", func(t *testing.T) {
		s := build(t)
		s.env.backupVerifyBase = func(storeOpsEnv, storeBinaries, storeBaseBackupManifest) error {
			return errors.New("pg_verifybackup: checksum mismatch")
		}
		if _, err := s.maintain(t, false); err == nil {
			t.Fatal("maintenance pruned behind an unverified base")
		}
		unchanged(t, s)
	})

	t.Run("a base manifest won't parse", func(t *testing.T) {
		s := build(t)
		if err := os.WriteFile(filepath.Join(s.paths.BackupDir, "base", "qm-base-20d", "manifest.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.maintain(t, false); err == nil {
			t.Fatal("maintenance guessed what WAL an unreadable base needs")
		}
		unchanged(t, s)
	})

	t.Run("a foreign base in the directory", func(t *testing.T) {
		s := build(t)
		m := s.base(t, "qm-base-foreign", time.Hour, 1, 415)
		m.InstallationID = "qm-other"
		m.Cluster.InstallationID = "qm-other"
		raw, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(m.Path, "manifest.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.maintain(t, false); err == nil {
			t.Fatal("maintenance pruned an archive two clusters share")
		}
		if len(s.archiveNames(t)) != 430 {
			t.Fatal("a failed run pruned WAL")
		}
	})
}

func TestStoreBackupMaintainMissingDeviceAndUnconfigured(t *testing.T) {
	s := newScratchBackupStore(t)
	s.paths.ArchiveDir = filepath.Join(t.TempDir(), "not-mounted", "wal")
	if _, err := s.maintain(t, false); err == nil || !strings.Contains(err.Error(), "wrong device") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(s.paths.ArchiveDir)); !os.IsNotExist(err) {
		t.Fatal("maintenance created directories where the backup device should be")
	}

	s.paths.ArchiveDir = ""
	res, err := s.maintain(t, false)
	if err != nil || res.Configured || !res.OK {
		t.Fatalf("unconfigured = %+v, %v", res, err)
	}
	drill, err := storeBackupDrillAt(s.env, storePathFlags{}, s.paths, time.Minute, true)
	if err != nil || drill.Configured {
		t.Fatalf("unconfigured drill = %+v, %v", drill, err)
	}
}

func TestStoreBackupMaintainReportsStaleStaging(t *testing.T) {
	s := newScratchBackupStore(t)
	s.base(t, "qm-base-a", time.Hour, 1, 10)
	s.segments(t, 1, 10, 15)
	// What a power cut mid-base-backup leaves: staging with no manifest.
	// Listing ignores it, so it isn't a recovery point, and maintenance
	// reports it rather than deleting a run it can't prove is dead.
	stage := filepath.Join(s.paths.BackupDir, "base", ".qm-base-died.abc123.tmp")
	if err := os.MkdirAll(filepath.Join(stage, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := maintainNow.Add(-day(2))
	if err := os.Chtimes(stage, old, old); err != nil {
		t.Fatal(err)
	}
	res, err := s.maintain(t, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.StaleStaging) != 1 || res.StaleStaging[0] != stage {
		t.Fatalf("staging = %v", res.StaleStaging)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("maintenance deleted staging on a guess")
	}
	if _, warnings := storeBackupDigestLines(s.health, maintainNow.Add(-time.Hour), maintainNow); len(warnings) != 1 {
		t.Fatalf("digest warnings = %v", warnings)
	}
}

func TestStoreBackupDrillRecordsTheNewestRecoveryPoint(t *testing.T) {
	s := newScratchBackupStore(t)
	s.base(t, "qm-base-old", day(5), 1, 100)
	s.base(t, "qm-base-new", time.Hour, 2, 40) // newest by time, earlier LSN
	var got storeRecoverOptions
	s.env.backupRunDrill = func(_ storeOpsEnv, _ storePathFlags, o storeRecoverOptions) (storeRecoverResult, error) {
		got = o
		return storeRecoverResult{OK: true, TargetTimeline: "2", Drill: &storeRecoverDrill{
			RecoveredLSN: "0/4000000", ReplaySeconds: 3.5, TotalSeconds: 9.25}}, nil
	}
	res, err := storeBackupDrillAt(s.env, storePathFlags{}, s.paths, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.Base != "qm-base-new" || !got.Drill || !got.TargetLatest {
		t.Fatalf("drill ran %+v", got)
	}
	if res.TotalSeconds != 9.25 {
		t.Fatalf("res = %+v", res)
	}
	if h, ok := loadStoreBackupDrillHealth(s.health); !ok || h.LastSuccessAt.IsZero() {
		t.Fatalf("health = %+v", h)
	}

	s.env.backupRunDrill = func(storeOpsEnv, storePathFlags, storeRecoverOptions) (storeRecoverResult, error) {
		return storeRecoverResult{}, errors.New("the archive lacks 000000020000000000000028")
	}
	if _, err := storeBackupDrillAt(s.env, storePathFlags{}, s.paths, time.Minute, true); err == nil {
		t.Fatal("a failed drill passed")
	}
	h, _ := loadStoreBackupDrillHealth(s.health)
	if h.Error == "" || h.LastSuccessAt.IsZero() {
		t.Fatalf("a failed drill lost the last success: %+v", h)
	}
}

func TestStoreBackupDigestNoise(t *testing.T) {
	dir := t.TempDir()
	maintain := storeBackupMaintainHealth{
		storeBackupMaintainResult: storeBackupMaintainResult{
			OK: true, Configured: true, At: maintainNow.Add(-time.Hour), BaseTaken: "qm-base-new",
			Bases: 31, OldestBaseAt: maintainNow.Add(-day(30)), NewestBaseAt: maintainNow.Add(-time.Hour),
			PrunedWALCount: 1400,
		},
		FirstRunAt: maintainNow.Add(-day(40)), LastSuccessAt: maintainNow.Add(-time.Hour),
	}
	if err := writeStoreBackupHealth(dir, storeBackupMaintainHealthFile, maintain); err != nil {
		t.Fatal(err)
	}
	drill := storeBackupDrillHealth{
		storeBackupDrillResult: storeBackupDrillResult{OK: true, At: maintainNow.Add(-day(2)), Base: "qm-base-x", TotalSeconds: 42},
		LastSuccessAt:          maintainNow.Add(-day(2)),
	}
	if err := writeStoreBackupHealth(dir, storeBackupDrillHealthFile, drill); err != nil {
		t.Fatal(err)
	}

	// Routine success is one quiet line, once.
	quiet, warnings := storeBackupDigestLines(dir, maintainNow.Add(-2*time.Hour), maintainNow)
	if len(warnings) != 0 || !strings.Contains(quiet, "a new base backup landed") || !strings.Contains(quiet, "1400 WAL") {
		t.Fatalf("quiet = %q warnings = %v", quiet, warnings)
	}
	if quiet, _ := storeBackupDigestLines(dir, maintainNow.Add(-30*time.Minute), maintainNow); quiet != "" {
		t.Fatalf("the same base backup got a second line: %q", quiet)
	}

	// Held files are loud, and they stay loud in every digest until
	// somebody settles them. They also replace the quiet line.
	maintain.Held = []storeBackupHeld{{"00000004000000000000000C.gz", "timeline history can't be proven: missing"}}
	_ = writeStoreBackupHealth(dir, storeBackupMaintainHealthFile, maintain)
	for _, since := range []time.Time{maintainNow.Add(-2 * time.Hour), maintainNow.Add(-30 * time.Minute)} {
		quiet, warnings := storeBackupDigestLines(dir, since, maintainNow)
		if quiet != "" || len(warnings) != 1 || !strings.Contains(warnings[0], "holding 1 file") {
			t.Fatalf("held quiet=%q warnings=%v", quiet, warnings)
		}
	}

	// Staleness is judged against the clock, because a timer that
	// stopped can't report its own absence.
	maintain.Held = nil
	maintain.NewestBaseAt = maintainNow.Add(-day(4))
	maintain.At = maintainNow.Add(-day(4))
	_ = writeStoreBackupHealth(dir, storeBackupMaintainHealthFile, maintain)
	if _, warnings := storeBackupDigestLines(dir, maintainNow.Add(-time.Hour), maintainNow); len(warnings) != 1 || !strings.Contains(warnings[0], "newest base backup is 4 days old") {
		t.Fatalf("stale warnings = %v", warnings)
	}

	maintain.NewestBaseAt, maintain.At = maintainNow, maintainNow
	maintain.Error = "store backup-maintain: taking a base backup failed, so nothing was deleted: pg_basebackup: connection refused"
	_ = writeStoreBackupHealth(dir, storeBackupMaintainHealthFile, maintain)
	drill.Error = "store backup-drill: recovering qm-base-x to the end of the archive failed: gap"
	_ = writeStoreBackupHealth(dir, storeBackupDrillHealthFile, drill)
	if _, warnings := storeBackupDigestLines(dir, maintainNow.Add(-time.Hour), maintainNow); len(warnings) != 2 {
		t.Fatalf("failure warnings = %v", warnings)
	}

	// A warning interrupts when it appears or changes, and then stays
	// in the file without repeating the notification every hour.
	in := digestInputs{backupWarnings: []string{"physical backups: the restore drill failed"}}
	d, next := buildDigestFor(in, digestState{}, Config{}, maintainNow)
	if !d.worthNotifying() {
		t.Fatal("a new backup failure didn't earn a notification")
	}
	again, _ := buildDigestFor(in, next, Config{}, maintainNow.Add(time.Hour))
	if again.worthNotifying() {
		t.Fatal("the same backup failure interrupted twice")
	}
	if len(next.BackupWarnings) != 1 {
		t.Fatalf("digest state = %+v", next.BackupWarnings)
	}
}
