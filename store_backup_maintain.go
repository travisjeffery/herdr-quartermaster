package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Scheduled physical backups, retention and WAL pruning
// (`quartermaster store backup-maintain` and `store backup-drill`).
// docs/store-physical-recovery.md carries the policy and the safety
// argument; the short version is that base backups define the recovery
// window, WAL pruning is derived from the bases that survive, and
// anything the code can't prove unneeded stays where it is.
//
// The timers are only wakeups. Whether a base backup is due comes from
// the age of the newest one on disk, so a machine that was off for a
// week takes exactly one base backup when it comes back, not seven,
// and a manual base backup pushes the next scheduled one out by a day.

const (
	// A base backup of this store is a few hundred megabytes, so daily
	// is nearly free, and it bounds replay: wherever a target sits in
	// the window, a base consistent within about a day before it
	// exists. Retention keeps 30 days of point-in-time recovery, plus
	// the anchor base just before the cutoff, without which the oldest
	// day of the window would have no base to start from.
	storeBackupBaseInterval = 24 * time.Hour
	storeBackupRetention    = 30 * 24 * time.Hour
	// The floor under the age rule. Seven daily bases is a week of
	// recovery points that no clock, outage or retention arithmetic
	// can delete, and the newest is never expired at all.
	storeBackupMinBases = 7
	// Age-based expiry only applies while fresh bases are landing. A
	// newest base older than this blocks expiry entirely, so a machine
	// that's been failing for weeks can't wake up and delete its last
	// good recovery points to satisfy an age rule. In practice the run
	// takes a base first and stops if that fails; this is the second
	// lock on the same door.
	storeBackupStaleAfter = 72 * time.Hour
	// How old the newest base may get before the digest says so, and how
	// long a physical drill may go without passing. Both carry grace
	// over their schedule, so a machine that slept through a weekend
	// doesn't get scolded before its persistent timers have run.
	storeBackupDigestStaleAfter = 48 * time.Hour
	storeBackupDrillStaleAfter  = 10 * 24 * time.Hour
	// Staging left by a base backup or an archive push that died
	// mid-write. Younger than this it might be a run in progress; older,
	// it's reported for the operator rather than deleted on a guess.
	storeBackupStagingStaleAfter = 24 * time.Hour

	storeBackupMaintainHealthFile = "store-backup-maintain.json"
	storeBackupDrillHealthFile    = "store-backup-drill.json"
)

// storeBackupPolicy is the retention arithmetic in one place, so the
// tests can shrink the window instead of fabricating a month of bases
// against the real constants. Production always uses the defaults:
// there is deliberately no config for this, because protection that
// waits on configuration isn't protection, and the logical dump's
// retention is a constant for the same reason.
type storeBackupPolicy struct {
	Interval   time.Duration
	Retention  time.Duration
	StaleAfter time.Duration
	MinBases   int
}

var defaultStoreBackupPolicy = storeBackupPolicy{
	Interval:   storeBackupBaseInterval,
	Retention:  storeBackupRetention,
	StaleAfter: storeBackupStaleAfter,
	MinBases:   storeBackupMinBases,
}

// storeBackupHeld is one archive file pruning kept because it couldn't
// prove the file unneeded. Held files are the noisy direction of the
// design: they surface in `store wal status` and the digest until the
// operator settles them.
type storeBackupHeld struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// storeBackupTimelineFloor is the first segment of one timeline that a
// retained base backup still needs. Pruning deletes strictly below it.
type storeBackupTimelineFloor struct {
	Timeline      uint32 `json:"timeline"`
	FirstRequired string `json:"first_required"`
}

type storeBackupMaintainResult struct {
	OK         bool      `json:"ok"`
	Configured bool      `json:"configured"`
	DryRun     bool      `json:"dry_run,omitempty"`
	At         time.Time `json:"at"`
	// BaseDue says the newest base had aged past the interval (or none
	// existed). BaseTaken names the base this run took, if it took one.
	BaseDue   bool   `json:"base_due"`
	BaseTaken string `json:"base_taken,omitempty"`
	// Bases is how many base backups the window holds after the run,
	// and the two ends say what the window actually covers.
	Bases          int                        `json:"bases"`
	OldestBase     string                     `json:"oldest_base,omitempty"`
	OldestBaseAt   time.Time                  `json:"oldest_base_at,omitzero"`
	NewestBase     string                     `json:"newest_base,omitempty"`
	NewestBaseAt   time.Time                  `json:"newest_base_at,omitzero"`
	RetentionDays  int                        `json:"retention_days"`
	ExpiredBases   []string                   `json:"expired_bases,omitempty"`
	PrunedWAL      []string                   `json:"pruned_wal,omitempty"`
	PrunedWALCount int                        `json:"pruned_wal_count"`
	PrunedBytes    int64                      `json:"pruned_bytes"`
	Floors         []storeBackupTimelineFloor `json:"timeline_floors,omitempty"`
	Held           []storeBackupHeld          `json:"held,omitempty"`
	// Blocked says why age-based expiry didn't apply, when it didn't.
	Blocked string `json:"blocked,omitempty"`
	// StaleStaging names staging a died run left behind, in the backup
	// directory or the archive. Maintenance reports it and never
	// deletes it: it can't tell a crashed run from a hung one.
	StaleStaging []string `json:"stale_staging,omitempty"`
}

// storeBackupMaintainHealth is what a maintenance run records where the
// digest and `store wal status` can read it. The pruned names aren't
// kept; the run's own output and --json have them, and a health file
// that grows by a day of segment names helps nobody.
type storeBackupMaintainHealth struct {
	storeBackupMaintainResult
	Error         string    `json:"error,omitempty"`
	FirstRunAt    time.Time `json:"first_run_at,omitzero"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
}

type storeBackupDrillResult struct {
	OK             bool      `json:"ok"`
	Configured     bool      `json:"configured"`
	At             time.Time `json:"at"`
	Base           string    `json:"base,omitempty"`
	RecoveredLSN   string    `json:"recovered_lsn,omitempty"`
	ReplaySeconds  float64   `json:"replay_seconds,omitempty"`
	TotalSeconds   float64   `json:"total_seconds,omitempty"`
	RequiredFrom   string    `json:"required_wal_from,omitempty"`
	RequiredThru   string    `json:"required_wal_through,omitempty"`
	TargetTimeline string    `json:"target_timeline,omitempty"`
}

type storeBackupDrillHealth struct {
	storeBackupDrillResult
	Error         string    `json:"error,omitempty"`
	LastSuccessAt time.Time `json:"last_success_at,omitzero"`
}

// ============================================================================
// The retention arithmetic
// ============================================================================

// storeBasesByAge orders bases oldest first by when they completed.
// listStoreBaseBackups sorts by start LSN, which is the right order for
// recovery and the wrong one here: after a point-in-time recovery the
// newest base sits on a new timeline at an earlier LSN than the bases
// it supersedes, and retention must not call it the oldest.
func storeBasesByAge(bases []storeBaseBackupManifest) []storeBaseBackupManifest {
	out := slices.Clone(bases)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CompletedAt.Equal(out[j].CompletedAt) {
			return out[i].CompletedAt.Before(out[j].CompletedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func storeBaseDue(bases []storeBaseBackupManifest, now time.Time, p storeBackupPolicy) bool {
	if len(bases) == 0 {
		return true
	}
	newest := storeBasesByAge(bases)[len(bases)-1]
	// A base with no recorded completion can't prove it's fresh.
	return newest.CompletedAt.IsZero() || !newest.CompletedAt.After(now.Add(-p.Interval))
}

// planStoreBaseExpiry splits bases into the window that stays and the
// bases the age rule expires. bases may include one synthetic entry for
// a base a dry run would take, marked by an empty Path; it counts
// toward the floor and the freshness check exactly as the real base
// would, and it is never itself expired.
//
// What stays: every base inside the retention window, the newest base
// at or before the cutoff (the anchor a recovery to the oldest day
// starts from), the newest MinBases bases whatever their age, and
// always the newest. When the newest base is stale, or dated in the
// future, or any base carries no completion time, nothing expires and
// blocked says why.
func planStoreBaseExpiry(bases []storeBaseBackupManifest, now time.Time, p storeBackupPolicy) (keep, expire []storeBaseBackupManifest, blocked string) {
	byAge := storeBasesByAge(bases)
	if len(byAge) == 0 {
		return nil, nil, ""
	}
	newest := byAge[len(byAge)-1]
	switch {
	case newest.CompletedAt.After(now.Add(time.Hour)):
		return byAge, nil, fmt.Sprintf("the newest base backup %s is dated %s, in the future; expiry won't trust this clock", newest.ID, newest.CompletedAt.UTC().Format(time.RFC3339))
	case newest.CompletedAt.IsZero() || now.Sub(newest.CompletedAt) > p.StaleAfter:
		return byAge, nil, fmt.Sprintf("the newest base backup %s is %s old; expiry only applies while fresh base backups are landing", newest.ID, storeBackupAge(now.Sub(newest.CompletedAt)))
	}
	for _, b := range byAge {
		if b.CompletedAt.IsZero() {
			return byAge, nil, fmt.Sprintf("base backup %s records no completion time, so its age can't be judged", b.ID)
		}
	}
	cutoff := now.Add(-p.Retention)
	keepID := map[string]bool{}
	anchor := ""
	for _, b := range byAge {
		if b.CompletedAt.After(cutoff) {
			keepID[b.ID] = true
		} else {
			anchor = b.ID // oldest first, so the last one seen is the newest at or before the cutoff
		}
	}
	if anchor != "" {
		keepID[anchor] = true
	}
	for _, b := range byAge[max(0, len(byAge)-p.MinBases):] {
		keepID[b.ID] = true
	}
	keepID[newest.ID] = true
	for _, b := range byAge {
		if keepID[b.ID] {
			keep = append(keep, b)
		} else {
			expire = append(expire, b)
		}
	}
	return keep, expire, ""
}

// planStoreWALPrune decides which archive files no retained base can
// need. It deletes nothing; it returns the stored names to prune, the
// files it held, and the floor it derived for each needed timeline.
//
// The proof, in brief: recovery from a base reads segments from the
// base's start segment onward, along a timeline path that holds the
// base, naming each segment with walTimelineForSegment. This walks
// every retained base against every timeline path the archive's
// history files can prove, and records the lowest segment of each
// timeline any of those recoveries could read. A segment below its
// timeline's floor is read by none of them. A timeline whose complete
// path holds no retained base is read by none of them either, because
// extending a path never adds a base it didn't already hold. A
// timeline whose history is missing or unreadable proves nothing, so
// its files stay, as do names that don't parse. History files stay
// forever: they're tiny, and the timeline math needs them.
func planStoreWALPrune(archive storeWALArchive, entries []os.DirEntry, retained []storeBaseBackupManifest) (prune []string, held []storeBackupHeld, floors []storeBackupTimelineFloor, err error) {
	if len(retained) == 0 {
		return nil, nil, nil, nil
	}
	segSize := retained[0].WALSegmentSize

	seen := map[uint32]bool{1: true}
	for name := range archive.files {
		if id, perr := strconv.ParseUint(name[:8], 16, 32); perr == nil && id != 0 {
			seen[uint32(id)] = true
		}
	}
	for _, b := range retained {
		seen[b.Timeline] = true
	}
	paths := map[uint32][]walTimeline{}
	unknown := map[uint32]string{}
	for tli := range seen {
		path, perr := archive.completeTimelinePath(tli)
		if perr != nil {
			unknown[tli] = perr.Error()
			continue
		}
		paths[tli] = path
	}

	// A retained base whose own timeline can't be proven, or whose WAL
	// through consistency isn't in the archive, stops the whole plan.
	// Pruning around a recovery point that's already broken would only
	// make the operator's problem harder to see.
	floor := map[uint32]uint64{}
	for _, b := range retained {
		start, _ := parsePGLSN(b.StartLSN)
		stop, _ := parsePGLSN(b.StopLSN)
		path, ok := paths[b.Timeline]
		if !ok {
			return nil, nil, nil, fmt.Errorf("base backup %s sits on timeline %d, whose history the archive can't prove: %s", b.ID, b.Timeline, unknown[b.Timeline])
		}
		if !walTimelineHolds(path, b.Timeline, start, stop) {
			return nil, nil, nil, fmt.Errorf("base backup %s (%s..%s) is outside timeline %d history", b.ID, b.StartLSN, b.StopLSN, b.Timeline)
		}
		startSeg := walSegNo(start, segSize)
		stopSeg := startSeg
		if stop > start {
			stopSeg = walSegNo(stop-1, segSize)
		}
		if last, present, missing := archive.archivedThrough(path, startSeg, segSize); !present || last < stopSeg {
			return nil, nil, nil, fmt.Errorf("the archive lacks %s, which base backup %s needs to reach consistency; refusing to prune around a broken recovery point", missing, b.ID)
		}
		for _, candidate := range paths {
			if !walTimelineHolds(candidate, b.Timeline, start, stop) {
				continue
			}
			// walTimelineForSegment gives each timeline on the path the
			// segments from the segment it began in up to the segment
			// its successor began in. Intersect that stretch with the
			// segments this base reads, and keep the lowest answer.
			for i, tl := range candidate {
				lo := max(startSeg, walSegNo(tl.Begin, segSize))
				hi := ^uint64(0)
				if i+1 < len(candidate) {
					hi = walSegNo(candidate[i+1].Begin, segSize)
				}
				if lo < hi {
					if cur, ok := floor[tl.TLI]; !ok || lo < cur {
						floor[tl.TLI] = lo
					}
				}
			}
		}
	}

	for _, ent := range entries {
		stored := ent.Name()
		if strings.HasPrefix(stored, ".") {
			continue // staging, reported separately when it goes stale
		}
		name := strings.TrimSuffix(stored, ".gz")
		if archive.files[name] != stored {
			if storeWALFileRE.MatchString(name) {
				continue // archived between the listing and this scan; the next run judges it
			}
			held = append(held, storeBackupHeld{stored, "not a name PostgreSQL archives"})
			continue
		}
		if strings.HasSuffix(name, ".history") {
			continue
		}
		segPart := name
		if i := strings.IndexByte(name, '.'); i >= 0 {
			segPart = name[:i] // .partial and .<offset>.backup name their segment first
		}
		tli, segno, ok := parseWALSegmentName(segPart, segSize)
		if !ok {
			held = append(held, storeBackupHeld{stored, "segment name doesn't parse at this cluster's segment size"})
			continue
		}
		if why, bad := unknown[tli]; bad {
			held = append(held, storeBackupHeld{stored, "timeline history can't be proven: " + why})
			continue
		}
		// A .backup file is tied out by the segment it names, on a
		// timeline whose path is known; it follows that segment's fate.
		// PostgreSQL doesn't need it for recovery, but there's no reason
		// to be braver with it than with the WAL itself.
		if first, needed := floor[tli]; !needed || segno < first {
			prune = append(prune, stored)
		}
	}
	slices.Sort(prune)
	sort.Slice(held, func(i, j int) bool { return held[i].Name < held[j].Name })
	timelines := make([]uint32, 0, len(floor))
	for tli := range floor {
		timelines = append(timelines, tli)
	}
	slices.Sort(timelines)
	for _, tli := range timelines {
		floors = append(floors, storeBackupTimelineFloor{tli, walSegmentName(tli, floor[tli], segSize)})
	}
	return prune, held, floors, nil
}

// storeBackupStaleStaging names dot-prefixed staging in dir older than
// the threshold: a base backup's .tmp directory, or an archive push's
// staging file, that a crash left behind.
func storeBackupStaleStaging(dir string, now time.Time) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), ".") || ent.Name() == ".backup-maintain.lock" {
			continue
		}
		if info, ierr := ent.Info(); ierr == nil && now.Sub(info.ModTime()) > storeBackupStagingStaleAfter {
			out = append(out, filepath.Join(dir, ent.Name()))
		}
	}
	slices.Sort(out)
	return out
}

// ============================================================================
// quartermaster store backup-maintain
// ============================================================================

type storeBackupMaintainOptions struct {
	DryRun       bool
	RecordHealth bool
	Policy       storeBackupPolicy
}

func storeBackupMaintainCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store backup-maintain", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	dryRun := fs.Bool("dry-run", false, "print exactly what a run would take, expire and prune, and change nothing")
	noHealth := fs.Bool("no-health", false, "do not record backup health")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store backup-maintain: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store backup-maintain takes no positional arguments, got %q", pos)
	}
	res, err := storeBackupMaintain(e, pf, storeBackupMaintainOptions{DryRun: *dryRun, RecordHealth: !*noHealth})
	if *asJSON {
		if err != nil {
			_ = emitStoreJSON(e.Stdout, struct {
				storeBackupMaintainResult
				Error string `json:"error"`
			}{res, err.Error()})
			return &exitError{code: 1}
		}
		return emitStoreJSON(e.Stdout, res)
	}
	writeStoreBackupMaintain(e.Stdout, res)
	return err
}

func writeStoreBackupMaintain(w io.Writer, res storeBackupMaintainResult) {
	if !res.Configured {
		fmt.Fprintln(w, "WAL archiving isn't configured, so there's no physical backup to maintain; the logical dump and its restore check still run")
		return
	}
	if res.DryRun {
		fmt.Fprintln(w, "dry run: nothing was changed")
	}
	switch {
	case res.BaseTaken != "":
		fmt.Fprintf(w, "took base backup %s and verified it\n", res.BaseTaken)
	case res.BaseDue && res.DryRun:
		fmt.Fprintln(w, "a base backup is due; a real run takes and verifies one before deleting anything")
	case res.NewestBase != "":
		fmt.Fprintf(w, "no base backup due: %s completed %s\n", res.NewestBase, res.NewestBaseAt.UTC().Format(time.RFC3339))
	}
	if res.Blocked != "" {
		fmt.Fprintf(w, "expiry didn't apply: %s\n", res.Blocked)
	}
	for _, id := range res.ExpiredBases {
		if res.DryRun {
			fmt.Fprintf(w, "would expire base backup %s\n", id)
		} else {
			fmt.Fprintf(w, "expired base backup %s\n", id)
		}
	}
	if res.DryRun {
		for _, name := range res.PrunedWAL {
			fmt.Fprintf(w, "would prune %s\n", name)
		}
	}
	if res.PrunedWALCount > 0 {
		what := "pruned"
		if res.DryRun {
			what = "would prune"
		}
		fmt.Fprintf(w, "%s %d WAL file(s), %s\n", what, res.PrunedWALCount, storeBackupBytes(res.PrunedBytes))
	} else if res.Bases > 0 {
		fmt.Fprintln(w, "no WAL is older than the retained base backups need")
	}
	for _, f := range res.Floors {
		fmt.Fprintf(w, "  timeline %d: %s is the first segment a retained base needs\n", f.Timeline, f.FirstRequired)
	}
	if res.Bases > 0 && res.OldestBase != "" {
		fmt.Fprintf(w, "the window holds %d base backup(s), %s through %s, for %d days of point-in-time recovery\n",
			res.Bases, res.OldestBaseAt.UTC().Format("2006-01-02"), res.NewestBaseAt.UTC().Format("2006-01-02"), res.RetentionDays)
	}
	for _, h := range res.Held {
		fmt.Fprintf(w, "held %s: %s\n", h.Name, h.Reason)
	}
	for _, s := range res.StaleStaging {
		fmt.Fprintf(w, "staging left by a died run, left in place for the operator: %s\n", s)
	}
}

func storeBackupBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

func storeBackupAge(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	default:
		return d.Round(time.Minute).String()
	}
}

func storeBackupMaintain(e storeOpsEnv, pf storePathFlags, o storeBackupMaintainOptions) (storeBackupMaintainResult, error) {
	e = e.withDefaults()
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeBackupMaintainResult{At: e.Now().UTC(), DryRun: o.DryRun}, err
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return storeBackupMaintainResult{At: e.Now().UTC(), DryRun: o.DryRun}, err
	}
	return storeBackupMaintainAt(e, pf, paths, bins, o)
}

// storeBackupMaintainAt runs one maintenance pass in an order that makes
// every failure safe: take a base backup if one is due, verify the
// newest, prove the retained window and its WAL, and only then delete,
// bases before WAL. A crash between the two deletions leaves orphaned
// WAL the next run prunes; the reverse order could leave a base whose
// WAL is gone. Any failure before the deletions deletes nothing.
func storeBackupMaintainAt(e storeOpsEnv, pf storePathFlags, paths storePaths, bins storeBinaries, o storeBackupMaintainOptions) (res storeBackupMaintainResult, resultErr error) {
	e = e.withDefaults()
	if o.Policy.MinBases == 0 {
		o.Policy = defaultStoreBackupPolicy
	}
	now := e.Now().UTC()
	res = storeBackupMaintainResult{At: now, DryRun: o.DryRun, RetentionDays: int(o.Policy.Retention.Hours() / 24)}
	if paths.ArchiveDir == "" {
		// The timers are installed with the store, and a store without
		// archiving shouldn't collect a failing unit four times a day.
		res.OK = true
		return res, nil
	}
	res.Configured = true
	defer func() {
		res.OK = resultErr == nil
		if o.RecordHealth && !o.DryRun {
			recordStoreBackupMaintainHealth(e, res, resultErr)
		}
	}()

	// A missing backup device must fail loud. Creating the directories
	// here would quietly start a second, empty archive on whatever
	// filesystem happens to be mounted at that path, and the run would
	// then prune against it.
	uid := e.Platform.getuid()
	for _, dir := range []string{paths.ArchiveDir, paths.BackupDir} {
		if err := checkStorePrivateDir(dir, uid); err != nil {
			return res, fmt.Errorf("store backup-maintain: %w (if the backup device isn't mounted, mount it; maintenance won't create directories on the wrong device)", err)
		}
	}
	if !o.DryRun {
		unlock, err := lockStoreBackupMaintenance(paths.BackupDir)
		if err != nil {
			return res, err
		}
		defer unlock()
	}
	meta, hasMeta, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil || !hasMeta || strings.TrimSpace(meta.InstallationID) == "" {
		return res, fmt.Errorf("store backup-maintain: cluster metadata %s is missing or invalid, so base backups can't be tied to this store: %v", paths.ClusterMetaPath(), err)
	}

	bases, _ := listStoreBaseBackups(paths.BackupDir)
	res.BaseDue = storeBaseDue(bases, now, o.Policy)
	var synthetic *storeBaseBackupManifest
	if res.BaseDue && o.DryRun {
		// The plan has to describe the run that would happen, and that
		// run adds a fresh base before it expires anything. The
		// synthetic base carries only its completion time, which is all
		// expiry reads; WAL floors come from the real retained bases,
		// because a base taken now starts at the archive's tail and can
		// only raise a floor, never lower one.
		synthetic = &storeBaseBackupManifest{ID: "(the base backup this run would take)", CompletedAt: now}
	} else if res.BaseDue {
		taken, terr := e.backupTakeBase(e, pf, storeBaseBackupOptions{})
		if terr != nil {
			return res, fmt.Errorf("store backup-maintain: taking a base backup failed, so nothing was deleted: %w", terr)
		}
		res.BaseTaken = taken.ID
		now = e.Now().UTC()
		res.At = now
	}
	// Re-list after taking one, and take the unusable entries seriously
	// now: a base whose manifest won't parse might need any WAL at all.
	bases, bad := listStoreBaseBackups(paths.BackupDir)
	if len(bases) > 0 {
		newest := storeBasesByAge(bases)[len(bases)-1]
		if err := e.backupVerifyBase(e, bins, newest); err != nil {
			return res, fmt.Errorf("store backup-maintain: the newest base backup %s didn't verify, so nothing was deleted: %w", newest.ID, err)
		}
	}
	if len(bad) > 0 {
		return res, fmt.Errorf("store backup-maintain: %d base backup(s) can't be read (first: %v); pruning can't prove what WAL they need, so nothing was deleted", len(bad), bad[0])
	}
	for _, b := range bases {
		if b.InstallationID != meta.InstallationID || b.SystemIdentifier != bases[0].SystemIdentifier || b.WALSegmentSize != bases[0].WALSegmentSize {
			return res, fmt.Errorf("store backup-maintain: base backup %s doesn't belong to this cluster (installation %s, system %s); the archive is dedicated to one cluster, so nothing was deleted", b.ID, b.InstallationID, b.SystemIdentifier)
		}
	}
	res.StaleStaging = append(storeBackupStaleStaging(filepath.Join(paths.BackupDir, storeBaseBackupSubdir), now),
		storeBackupStaleStaging(paths.ArchiveDir, now)...)
	slices.Sort(res.StaleStaging)

	planned := bases
	if synthetic != nil {
		planned = append(slices.Clone(bases), *synthetic)
	}
	keep, expire, blocked := planStoreBaseExpiry(planned, now, o.Policy)
	res.Blocked = blocked
	var retained []storeBaseBackupManifest
	for _, b := range keep {
		if b.Path != "" {
			retained = append(retained, b)
		}
	}
	res.Bases = len(keep)
	if len(retained) > 0 {
		byAge := storeBasesByAge(retained)
		res.OldestBase, res.OldestBaseAt = byAge[0].ID, byAge[0].CompletedAt
		res.NewestBase, res.NewestBaseAt = byAge[len(byAge)-1].ID, byAge[len(byAge)-1].CompletedAt
	}
	if synthetic != nil {
		res.NewestBase, res.NewestBaseAt = synthetic.ID, synthetic.CompletedAt
	}
	if synthetic != nil && res.Bases > 0 && len(retained) == 0 {
		return res, nil // the first base backup; there is no WAL it doesn't need
	}

	archive, err := readStoreWALArchive(paths.ArchiveDir)
	if err != nil {
		return res, fmt.Errorf("store backup-maintain: %w; nothing was deleted", err)
	}
	entries, err := os.ReadDir(paths.ArchiveDir)
	if err != nil {
		return res, err
	}
	prune, held, floors, err := planStoreWALPrune(archive, entries, retained)
	if err != nil {
		return res, fmt.Errorf("store backup-maintain: %w; nothing was deleted", err)
	}
	res.Held, res.Floors = held, floors
	for _, name := range prune {
		if info, ierr := os.Stat(filepath.Join(paths.ArchiveDir, name)); ierr == nil {
			res.PrunedBytes += info.Size()
		}
	}
	if o.DryRun {
		for _, b := range expire {
			res.ExpiredBases = append(res.ExpiredBases, b.ID)
		}
		res.PrunedWAL = prune
		res.PrunedWALCount = len(prune)
		return res, nil
	}

	// Expire by renaming into staging first. A recursive delete that
	// dies halfway would otherwise leave a listed base with a manifest
	// and no data, which blocks every later run; a dot directory is
	// ignored by listing and reported as stale staging if it lingers.
	root := filepath.Join(paths.BackupDir, storeBaseBackupSubdir)
	for _, b := range expire {
		suffix, serr := storeRandSuffix()
		if serr != nil {
			return res, serr
		}
		gone := filepath.Join(root, "."+b.ID+"."+suffix+".expired")
		if err := os.Rename(b.Path, gone); err != nil {
			return res, fmt.Errorf("store backup-maintain: expire %s: %w", b.ID, err)
		}
		res.ExpiredBases = append(res.ExpiredBases, b.ID)
		if err := fsyncStorePath(root); err != nil {
			return res, err
		}
		if err := os.RemoveAll(gone); err != nil {
			return res, fmt.Errorf("store backup-maintain: remove expired %s: %w", b.ID, err)
		}
	}
	var prunedBytes int64
	for _, name := range prune {
		p := filepath.Join(paths.ArchiveDir, name)
		info, ierr := os.Stat(p)
		if err := os.Remove(p); err != nil {
			res.PrunedBytes = prunedBytes
			res.PrunedWALCount = len(res.PrunedWAL)
			return res, fmt.Errorf("store backup-maintain: prune %s: %w", name, err)
		}
		if ierr == nil {
			prunedBytes += info.Size()
		}
		res.PrunedWAL = append(res.PrunedWAL, name)
	}
	res.PrunedBytes = prunedBytes
	res.PrunedWALCount = len(res.PrunedWAL)
	if len(prune) > 0 {
		if err := fsyncStorePath(paths.ArchiveDir); err != nil {
			return res, err
		}
	}
	return res, nil
}

// lockStoreBackupMaintenance serializes maintenance runs. A manual run
// that meets the timer waits, then finds a fresh base and little to do.
func lockStoreBackupMaintenance(backupDir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(backupDir, ".backup-maintain.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// ============================================================================
// quartermaster store backup-drill
// ============================================================================

func storeBackupDrillCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store backup-drill", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	timeout := fs.Duration("timeout", storeRecoverDefaultTimeout, "how long recovery may take")
	noHealth := fs.Bool("no-health", false, "do not record backup health")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store backup-drill: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store backup-drill takes no positional arguments, got %q", pos)
	}
	res, err := storeBackupDrill(e, pf, *timeout, !*noHealth)
	if *asJSON {
		if err != nil {
			_ = emitStoreJSON(e.Stdout, struct {
				storeBackupDrillResult
				Error string `json:"error"`
			}{res, err.Error()})
			return &exitError{code: 1}
		}
		return emitStoreJSON(e.Stdout, res)
	}
	switch {
	case !res.Configured:
		fmt.Fprintln(e.Stdout, "WAL archiving isn't configured, so there's no physical restore to drill")
	case err == nil:
		fmt.Fprintf(e.Stdout, "the physical restore drill passed: %s replayed to %s in %.2fs (%.2fs of replay)\n", res.Base, res.RecoveredLSN, res.TotalSeconds, res.ReplaySeconds)
	}
	return err
}

func storeBackupDrill(e storeOpsEnv, pf storePathFlags, timeout time.Duration, recordHealth bool) (storeBackupDrillResult, error) {
	e = e.withDefaults()
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeBackupDrillResult{At: e.Now().UTC()}, err
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return storeBackupDrillResult{At: e.Now().UTC()}, err
	}
	return storeBackupDrillAt(e, pf, paths, timeout, recordHealth)
}

// storeBackupDrillAt rehearses the recovery the operator would actually
// run after losing the store's disk: the newest base backup, replayed
// through the end of the archive, in the isolated copy `store recover
// --drill` already builds. It names the base explicitly, because the
// newest base by completion isn't always the one at the highest LSN,
// and the drill's job is to prove today's recovery point, not a
// superseded branch's.
func storeBackupDrillAt(e storeOpsEnv, pf storePathFlags, paths storePaths, timeout time.Duration, recordHealth bool) (res storeBackupDrillResult, resultErr error) {
	e = e.withDefaults()
	res = storeBackupDrillResult{At: e.Now().UTC()}
	if paths.ArchiveDir == "" {
		res.OK = true
		return res, nil
	}
	res.Configured = true
	defer func() {
		res.OK = resultErr == nil
		if recordHealth {
			recordStoreBackupDrillHealth(e, res, resultErr)
		}
	}()
	uid := e.Platform.getuid()
	for _, dir := range []string{paths.ArchiveDir, paths.BackupDir} {
		if err := checkStorePrivateDir(dir, uid); err != nil {
			return res, fmt.Errorf("store backup-drill: %w (if the backup device isn't mounted, mount it)", err)
		}
	}
	meta, hasMeta, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil || !hasMeta {
		return res, fmt.Errorf("store backup-drill: cluster metadata %s is missing or invalid: %v", paths.ClusterMetaPath(), err)
	}
	bases, _ := listStoreBaseBackups(paths.BackupDir)
	var mine []storeBaseBackupManifest
	for _, b := range bases {
		if b.InstallationID == meta.InstallationID {
			mine = append(mine, b)
		}
	}
	if len(mine) == 0 {
		return res, fmt.Errorf("store backup-drill: no base backup for this store in %s; run `quartermaster store backup-maintain` first", filepath.Join(paths.BackupDir, storeBaseBackupSubdir))
	}
	newest := storeBasesByAge(mine)[len(mine)-1]
	res.Base = newest.ID
	recovered, err := e.backupRunDrill(e, pf, storeRecoverOptions{
		Base: newest.ID, TargetLatest: true, TargetTimeline: "latest", Drill: true, Timeout: timeout,
	})
	res.RequiredFrom, res.RequiredThru, res.TargetTimeline = recovered.RequiredFrom, recovered.RequiredThrough, recovered.TargetTimeline
	if err != nil {
		return res, fmt.Errorf("store backup-drill: recovering %s to the end of the archive failed: %w", newest.ID, err)
	}
	if recovered.Drill == nil {
		return res, errors.New("store backup-drill: recovery reported no drill result")
	}
	res.RecoveredLSN = recovered.Drill.RecoveredLSN
	res.ReplaySeconds = recovered.Drill.ReplaySeconds
	res.TotalSeconds = recovered.Drill.TotalSeconds
	return res, nil
}

// ============================================================================
// Recorded health, and what the digest and status say about it
// ============================================================================

func (e storeOpsEnv) backupHealthDir() string {
	if e.backupHealthDirOverride != "" {
		return e.backupHealthDirOverride
	}
	return stateDir()
}

func writeStoreBackupHealth(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeStorePrivateFile(filepath.Join(dir, name), append(raw, '\n'))
}

func loadStoreBackupMaintainHealth(dir string) (storeBackupMaintainHealth, bool) {
	var h storeBackupMaintainHealth
	raw, err := os.ReadFile(filepath.Join(dir, storeBackupMaintainHealthFile))
	if err != nil || json.Unmarshal(raw, &h) != nil {
		return h, false
	}
	return h, true
}

func loadStoreBackupDrillHealth(dir string) (storeBackupDrillHealth, bool) {
	var h storeBackupDrillHealth
	raw, err := os.ReadFile(filepath.Join(dir, storeBackupDrillHealthFile))
	if err != nil || json.Unmarshal(raw, &h) != nil {
		return h, false
	}
	return h, true
}

func recordStoreBackupMaintainHealth(e storeOpsEnv, res storeBackupMaintainResult, runErr error) {
	dir := e.backupHealthDir()
	prev, _ := loadStoreBackupMaintainHealth(dir)
	h := storeBackupMaintainHealth{storeBackupMaintainResult: res, FirstRunAt: prev.FirstRunAt, LastSuccessAt: prev.LastSuccessAt}
	h.PrunedWAL = nil
	if h.FirstRunAt.IsZero() {
		h.FirstRunAt = res.At
	}
	if runErr != nil {
		h.Error = runErr.Error()
		// A failed run may not have gotten far enough to describe the
		// window. Keep the last description it did earn, so the digest
		// can still say how old the newest base is.
		if h.Bases == 0 {
			h.Bases, h.OldestBase, h.OldestBaseAt = prev.Bases, prev.OldestBase, prev.OldestBaseAt
			h.NewestBase, h.NewestBaseAt, h.Floors = prev.NewestBase, prev.NewestBaseAt, prev.Floors
		}
		_ = e.RecordSourceError(SourcePGBackupMaintain, runErr, res.At, false)
	} else {
		h.LastSuccessAt = res.At
		if err := e.RecordSourceOK(SourcePGBackupMaintain, res.At); err != nil {
			fmt.Fprintf(e.Stderr, "quartermaster: warning: record %s health: %v\n", SourcePGBackupMaintain, err)
		}
	}
	if err := writeStoreBackupHealth(dir, storeBackupMaintainHealthFile, h); err != nil {
		fmt.Fprintf(e.Stderr, "quartermaster: warning: record backup maintenance health: %v\n", err)
	}
}

func recordStoreBackupDrillHealth(e storeOpsEnv, res storeBackupDrillResult, runErr error) {
	dir := e.backupHealthDir()
	prev, _ := loadStoreBackupDrillHealth(dir)
	h := storeBackupDrillHealth{storeBackupDrillResult: res, LastSuccessAt: prev.LastSuccessAt}
	if runErr != nil {
		h.Error = runErr.Error()
		_ = e.RecordSourceError(SourcePGPhysicalDrill, runErr, res.At, false)
	} else {
		h.LastSuccessAt = res.At
		if err := e.RecordSourceOK(SourcePGPhysicalDrill, res.At); err != nil {
			fmt.Fprintf(e.Stderr, "quartermaster: warning: record %s health: %v\n", SourcePGPhysicalDrill, err)
		}
	}
	if err := writeStoreBackupHealth(dir, storeBackupDrillHealthFile, h); err != nil {
		fmt.Fprintf(e.Stderr, "quartermaster: warning: record backup drill health: %v\n", err)
	}
}

// storeBackupDigestLines applies the digest's noise rule to backups: an
// exception gets a warning line and keeps it until a run fixes it,
// while routine success is one quiet line in the digest that follows
// it, and then nothing. Staleness is judged here, against the clock,
// rather than recorded by the runs, because a timer that stopped
// running can't be the thing that reports its own absence.
func storeBackupDigestLines(dir string, since, now time.Time) (quiet string, warnings []string) {
	maintain, hasMaintain := loadStoreBackupMaintainHealth(dir)
	drill, hasDrill := loadStoreBackupDrillHealth(dir)
	if !hasMaintain && !hasDrill {
		return "", nil
	}
	if hasMaintain {
		switch {
		case maintain.Error != "":
			warnings = append(warnings, "physical backups: maintenance is failing ("+shortStoreBackupError(maintain.Error)+"); `quartermaster store backup-maintain --dry-run` shows the current plan")
		case !maintain.NewestBaseAt.IsZero() && now.Sub(maintain.NewestBaseAt) > storeBackupDigestStaleAfter:
			warnings = append(warnings, fmt.Sprintf("physical backups: the newest base backup is %s old and maintenance last ran %s ago; the recovery window is shrinking from the front", storeBackupAge(now.Sub(maintain.NewestBaseAt)), storeBackupAge(now.Sub(maintain.At))))
		}
		if maintain.Error == "" && maintain.Blocked != "" {
			warnings = append(warnings, "physical backups: "+maintain.Blocked)
		}
		if len(maintain.Held) > 0 {
			reasons := map[string]int{}
			for _, h := range maintain.Held {
				reasons[h.Reason]++
			}
			parts := make([]string, 0, len(reasons))
			for reason, n := range reasons {
				parts = append(parts, fmt.Sprintf("%d × %s", n, reason))
			}
			slices.Sort(parts)
			warnings = append(warnings, fmt.Sprintf("physical backups: WAL pruning is holding %d file(s) it can't prove unneeded (%s), so the archive will keep growing past the window", len(maintain.Held), strings.Join(parts, "; ")))
		}
		if len(maintain.StaleStaging) > 0 {
			warnings = append(warnings, fmt.Sprintf("physical backups: %d staging path(s) from a died run are still in place, starting with %s", len(maintain.StaleStaging), maintain.StaleStaging[0]))
		}
	}
	switch {
	case hasDrill && drill.Error != "":
		warnings = append(warnings, "physical backups: the restore drill failed ("+shortStoreBackupError(drill.Error)+"); the newest recovery point isn't proven")
	case hasDrill && !drill.LastSuccessAt.IsZero() && now.Sub(drill.LastSuccessAt) > storeBackupDrillStaleAfter:
		warnings = append(warnings, fmt.Sprintf("physical backups: the restore drill last passed %s ago", storeBackupAge(now.Sub(drill.LastSuccessAt))))
	case !hasDrill && hasMaintain && !maintain.FirstRunAt.IsZero() && now.Sub(maintain.FirstRunAt) > storeBackupDrillStaleAfter:
		warnings = append(warnings, "physical backups: no restore drill has run yet, so recovery from the archive isn't proven")
	}
	if len(warnings) > 0 || since.IsZero() {
		return "", warnings
	}
	// One quiet line, for whichever routine thing happened since the
	// last digest. A drill outranks a base backup; both would be noise.
	if hasDrill && drill.Error == "" && drill.At.After(since) && !drill.At.After(now) {
		return fmt.Sprintf("the physical restore drill passed in %.0fs, replaying %s to the end of the archive; %s", drill.TotalSeconds, drill.Base, storeBackupWindowWords(maintain, hasMaintain)), nil
	}
	if hasMaintain && maintain.BaseTaken != "" && maintain.At.After(since) && !maintain.At.After(now) {
		line := "a new base backup landed"
		if maintain.PrunedWALCount > 0 {
			line += fmt.Sprintf(" and %d WAL file(s) past the window were pruned", maintain.PrunedWALCount)
		}
		return line + "; " + storeBackupWindowWords(maintain, true), nil
	}
	return "", nil
}

func storeBackupWindowWords(m storeBackupMaintainHealth, ok bool) string {
	if !ok || m.Bases == 0 {
		return "the archive is current"
	}
	return fmt.Sprintf("%d base backups cover point-in-time recovery since %s", m.Bases, m.OldestBaseAt.UTC().Format("2006-01-02"))
}

func shortStoreBackupError(s string) string {
	s = strings.TrimPrefix(s, "store backup-maintain: ")
	s = strings.TrimPrefix(s, "store backup-drill: ")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

// storeBackupHealthSummary is the non-gating maintenance picture `store
// wal status` shows beside its frontier proof. Held files don't make
// the archive unprotective, so they don't touch ok; they do get named,
// every time, until somebody settles them.
type storeBackupHealthSummary struct {
	Maintain *storeBackupMaintainHealth `json:"maintain,omitempty"`
	Drill    *storeBackupDrillHealth    `json:"drill,omitempty"`
	Warnings []string                   `json:"warnings,omitempty"`
}

func loadStoreBackupHealthSummary(dir string, now time.Time) *storeBackupHealthSummary {
	maintain, hasMaintain := loadStoreBackupMaintainHealth(dir)
	drill, hasDrill := loadStoreBackupDrillHealth(dir)
	if !hasMaintain && !hasDrill {
		return nil
	}
	s := &storeBackupHealthSummary{}
	if hasMaintain {
		s.Maintain = &maintain
	}
	if hasDrill {
		s.Drill = &drill
	}
	_, s.Warnings = storeBackupDigestLines(dir, time.Time{}, now)
	return s
}

func writeStoreBackupHealthSummary(w io.Writer, s *storeBackupHealthSummary) {
	if s == nil {
		return
	}
	if m := s.Maintain; m != nil && m.Bases > 0 {
		fmt.Fprintf(w, "  backups: %d base backup(s) from %s to %s, maintenance last ran %s\n",
			m.Bases, m.OldestBaseAt.UTC().Format("2006-01-02"), m.NewestBaseAt.UTC().Format("2006-01-02 15:04Z"), m.At.UTC().Format("2006-01-02 15:04Z"))
		for _, h := range m.Held {
			fmt.Fprintf(w, "  held %s: %s\n", h.Name, h.Reason)
		}
	}
	if d := s.Drill; d != nil && d.Error == "" {
		fmt.Fprintf(w, "  restore drill: passed %s in %.2fs (%s to %s)\n", d.At.UTC().Format("2006-01-02 15:04Z"), d.TotalSeconds, d.Base, d.RecoveredLSN)
	}
	for _, warning := range s.Warnings {
		fmt.Fprintf(w, "  WARNING: %s\n", warning)
	}
}
