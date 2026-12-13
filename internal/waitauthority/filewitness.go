package waitauthority

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileWitness is a durable, rollback-independent Witness backed by an
// append-only framed log in a directory that must live outside (and on a
// different device from) the storage owner's data directory.
//
// Layout under Dir:
//
//	authority-witness.log   genesis frame, then one frame per sealed commit
//	authority-witness.lock  flock target serializing appenders across processes
//
// Every frame is "QMW1" | uint32 payload length | uint32 CRC-32C | JSON payload.
// Each payload names its sequence number and the SHA-256 of the previous
// payload, so reordering, deletion, or splicing is detected even when the
// state-root chain would happen to line up.
//
// Ordering: AppendCommit writes the frame and fsyncs the log BEFORE returning,
// and the Engine only commits the storage transaction after AppendCommit
// returns. A write or fsync error leaves the outcome uncertain: the handle is
// poisoned and every later call fails, so the caller enters the STOPPED barrier
// instead of admitting the commit twice or forgetting it.
//
// Fail-closed reads: a missing log, a torn or corrupt frame anywhere
// (including a partial tail), a broken chain, or a foreign installation is an
// error. Nothing in this type truncates, re-anchors, or re-enrolls a log;
// InitFileWitness refuses a directory that already holds one.
type FileWitness struct {
	mu        chan struct{}
	dir       string
	logPath   string
	lockPath  string
	opts      FileWitnessOptions
	indep     WitnessIndependence
	witnessID string
	poisoned  error

	// testHooks inject faults between write and fsync in crash-safety tests.
	testHooks fileWitnessHooks
}

type fileWitnessHooks struct {
	afterWrite func() error
	beforeSync func() error
}

// FileWitnessOptions configures where a FileWitness lives and which data
// directories it must be independent from.
type FileWitnessOptions struct {
	// Dir is the absolute witness directory.
	Dir string
	// ProtectedPaths are directories the witness must not live inside, must not
	// contain, and (unless AllowSameDevice) must not share a device with — the
	// storage owner's PGDATA in production.
	ProtectedPaths []string
	// AllowSameDevice accepts a witness on the same device as a protected path.
	// It exists for isolated fixtures only; WitnessIndependence reports it so a
	// same-device witness can never be mistaken for an independent one.
	AllowSameDevice bool
	// CompactAboveBytes triggers compaction after an append once the log grows
	// past this size (0 = 64 MiB default, negative = never).
	CompactAboveBytes int64
	// RetainEntries is how many most-recent commits keep replayable redo after
	// compaction (0 = 64 default).
	RetainEntries int
}

// WitnessIndependence records how the witness location was qualified.
type WitnessIndependence struct {
	Dir                string   `json:"dir"`
	ProtectedPaths     []string `json:"protected_paths"`
	SeparateDevice     bool     `json:"separate_device"`
	SameDeviceOverride bool     `json:"same_device_override"`
	OwnerOnly          bool     `json:"owner_only"`
}

// Qualified reports whether the witness location meets the independence rules
// without any override.
func (i WitnessIndependence) Qualified() bool {
	return i.SeparateDevice && i.OwnerOnly && !i.SameDeviceOverride
}

var (
	// ErrWitnessMissing means the witness directory or log does not exist.
	ErrWitnessMissing = errors.New("authority witness log is missing")
	// ErrWitnessCorrupt means a frame failed framing, checksum, chain, or
	// content validation (a torn tail is corruption, never silently dropped).
	ErrWitnessCorrupt = errors.New("authority witness log is corrupt or torn")
	// ErrWitnessForeign means the witness is enrolled for another installation,
	// lineage, or epoch.
	ErrWitnessForeign = errors.New("authority witness belongs to a different installation")
	// ErrWitnessNotIndependent means the witness shares a location or device
	// with a protected data directory.
	ErrWitnessNotIndependent = errors.New("authority witness is not independent of the protected data directory")
	// ErrWitnessInsecure means the witness location is not private to this
	// identity (group/other access, foreign owner, symlink, or an ancestor
	// another identity could rewrite).
	ErrWitnessInsecure = errors.New("authority witness location is not private to this identity")
	// ErrWitnessExists means enrollment found an existing witness log.
	ErrWitnessExists = errors.New("authority witness already enrolled in this directory")
	// ErrWitnessUncertain means a previous append failed between write and
	// fsync, so whether it is durable is unknown.
	ErrWitnessUncertain = errors.New("authority witness append outcome is uncertain")
	// ErrWitnessRejected means an append did not extend the witness frontier
	// (stale fence, gap, root mismatch, clock rollback, foreign record).
	ErrWitnessRejected = errors.New("authority witness rejected commit")
)

const (
	fileWitnessLogName  = "authority-witness.log"
	fileWitnessLockName = "authority-witness.lock"
	fileWitnessTmpName  = "authority-witness.log.compact"
	fileWitnessMagic    = "QMW1"
	fileWitnessFormat   = 1
	fileWitnessHdrLen   = 12
	// fileWitnessMaxFrame bounds a single frame so a corrupt length cannot
	// drive an unbounded allocation.
	fileWitnessMaxFrame = 1 << 30

	fileWitnessKindGenesis = "genesis"
	fileWitnessKindCommit  = "commit"

	defaultWitnessCompactAbove = 64 << 20
	defaultWitnessRetain       = 64
)

// defaultWitnessLockTimeout bounds flock/mutex acquisition when the caller did
// not set a deadline on ctx; an explicit caller deadline is always honored.
var defaultWitnessLockTimeout = 10 * time.Second

func witnessLockContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultWitnessLockTimeout)
}

var fileWitnessCRC = crc32.MakeTable(crc32.Castagnoli)

type fileWitnessFrame struct {
	Kind            string               `json:"kind"`
	Seq             uint64               `json:"seq"`
	PrevFrameDigest string               `json:"prev_frame_digest"`
	Genesis         *fileWitnessGenesis  `json:"genesis,omitempty"`
	Commit          *WitnessCommitRecord `json:"commit,omitempty"`
}

type fileWitnessGenesis struct {
	Format                 int       `json:"format"`
	WitnessID              string    `json:"witness_id"`
	Generation             uint64    `json:"generation"`
	InstallationID         string    `json:"installation_id"`
	HistoryLineage         string    `json:"history_lineage"`
	Epoch                  uint64    `json:"epoch"`
	FenceTerm              uint64    `json:"fence_term"`
	CheckpointPos          uint64    `json:"checkpoint_pos"`
	CheckpointRoot         string    `json:"checkpoint_root"`
	CheckpointSnapshotJSON []byte    `json:"checkpoint_snapshot_json"`
	TimeHighWater          time.Time `json:"time_high_water"`
	CreatedAt              time.Time `json:"created_at"`
}

// fileWitnessState is the validated in-memory view of one log read.
type fileWitnessState struct {
	genesis       fileWitnessGenesis
	entries       []WitnessCommitRecord
	fenceTerm     uint64
	timeHighWater time.Time
	lastDigest    string
	nextSeq       uint64
	size          int64
	// file identifies the log inode that was validated, so an append lands
	// in exactly that file.
	file    fs.FileInfo
	pending bool
}

func (s *fileWitnessState) latestPos() uint64 {
	if n := len(s.entries); n > 0 {
		return s.entries[n-1].CommitPos
	}
	return s.genesis.CheckpointPos
}

func (s *fileWitnessState) latestRoot() string {
	if n := len(s.entries); n > 0 {
		return s.entries[n-1].NewStateRoot
	}
	return s.genesis.CheckpointRoot
}

// validateNext checks that rec extends the frontier exactly as InMemoryWitness
// would: same installation/lineage/epoch, non-decreasing fence term, next
// commit position, chained prev root, replayable redo whose digest is the new
// root, and no clock rollback.
func (s *fileWitnessState) validateNext(rec WitnessCommitRecord) error {
	g := s.genesis
	if rec.InstallationID != g.InstallationID || rec.HistoryLineage != g.HistoryLineage {
		return fmt.Errorf("installation/lineage %s/%s does not match witness %s/%s",
			rec.InstallationID, rec.HistoryLineage, g.InstallationID, g.HistoryLineage)
	}
	if rec.Epoch != g.Epoch {
		return fmt.Errorf("epoch %d does not match witness epoch %d", rec.Epoch, g.Epoch)
	}
	if rec.FenceTerm < s.fenceTerm {
		return fmt.Errorf("stale fence term %d < witness term %d", rec.FenceTerm, s.fenceTerm)
	}
	if want := s.latestPos() + 1; rec.CommitPos != want {
		return fmt.Errorf("non-contiguous commit_pos %d, want %d", rec.CommitPos, want)
	}
	if want := s.latestRoot(); rec.PrevStateRoot != want {
		return fmt.Errorf("prev_state_root %s does not chain to witness root %s", rec.PrevStateRoot, want)
	}
	if len(rec.RedoSnapshotJSON) == 0 {
		return errors.New("commit carries no replayable redo payload")
	}
	if got := SHA256Digest(rec.RedoSnapshotJSON); got != rec.NewStateRoot {
		return fmt.Errorf("redo digest %s does not match new_state_root %s", got, rec.NewStateRoot)
	}
	var redo struct {
		Meta InstallationMeta `json:"meta"`
	}
	if err := json.Unmarshal(rec.RedoSnapshotJSON, &redo); err != nil || redo.Meta.InstallationID != g.InstallationID || redo.Meta.HistoryLineage != g.HistoryLineage || redo.Meta.Epoch != rec.Epoch || redo.Meta.CommitPos != rec.CommitPos || redo.Meta.FenceTerm != rec.FenceTerm || !redo.Meta.LastTimeHighWater.Equal(rec.CommittedAt) {
		return errors.New("redo snapshot metadata does not match the commit")
	}
	if rec.CommittedAt.IsZero() {
		return errors.New("commit has no committed_at")
	}
	if !s.timeHighWater.IsZero() && rec.CommittedAt.Before(s.timeHighWater) {
		return fmt.Errorf("clock rollback: committed_at %s < high-water %s",
			rec.CommittedAt.UTC().Format(time.RFC3339Nano), s.timeHighWater.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

func (s *fileWitnessState) apply(rec WitnessCommitRecord) {
	cp := rec
	cp.RedoSnapshotJSON = append([]byte(nil), rec.RedoSnapshotJSON...)
	s.entries = append(s.entries, cp)
	if rec.FenceTerm > s.fenceTerm {
		s.fenceTerm = rec.FenceTerm
	}
	if rec.CommittedAt.After(s.timeHighWater) {
		s.timeHighWater = rec.CommittedAt
	}
}

// InitFileWitness explicitly enrolls a new witness in opts.Dir anchored at the
// certified checkpoint snap (the storage owner's current committed state). It
// refuses a directory that already holds a witness log: there is no automatic
// re-enrollment or baseline reset.
func InitFileWitness(opts FileWitnessOptions, snap *StateSnapshot, now time.Time) (*FileWitness, error) {
	if snap == nil {
		return nil, errors.New("witness enrollment requires a checkpoint snapshot")
	}
	if !ValidateIdentifier(snap.Meta.InstallationID) || strings.TrimSpace(snap.Meta.HistoryLineage) == "" {
		return nil, fmt.Errorf("witness enrollment requires a valid installation and lineage (got %q/%q)",
			snap.Meta.InstallationID, snap.Meta.HistoryLineage)
	}
	dir, err := cleanWitnessDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	// Qualify the parent and the planned path before creating anything, so a
	// rejected location (inside PGDATA, under a shared or symlinked parent)
	// is never touched.
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := prequalifyWitnessDir(dir, opts); err != nil {
			return nil, err
		}
	}
	if err := os.Mkdir(dir, 0o700); err == nil {
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("create witness dir: %w", err)
	}
	opts.Dir = dir
	indep, err := checkWitnessLocation(opts)
	if err != nil {
		return nil, err
	}
	w := newFileWitness(opts, indep)
	marker, err := openNoFollow(w.lockPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil, ErrWitnessExists
	}
	if err != nil {
		return nil, err
	}
	if err := marker.Close(); err != nil {
		return nil, err
	}
	unlock, err := w.lockFile(context.Background(), true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := os.Lstat(w.logPath); err == nil {
		return nil, fmt.Errorf("%w: %s", ErrWitnessExists, w.logPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("stat witness log: %w", err)
	}
	raw, err := MarshalSnapshotDeterministic(snap)
	if err != nil {
		return nil, err
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, fmt.Errorf("mint witness id: %w", err)
	}
	g := fileWitnessGenesis{
		Format:                 fileWitnessFormat,
		WitnessID:              "wit-" + hex.EncodeToString(idBytes[:]),
		InstallationID:         snap.Meta.InstallationID,
		HistoryLineage:         snap.Meta.HistoryLineage,
		Epoch:                  snap.Meta.Epoch,
		FenceTerm:              snap.Meta.FenceTerm,
		CheckpointPos:          snap.Meta.CommitPos,
		CheckpointRoot:         SHA256Digest(raw),
		CheckpointSnapshotJSON: raw,
		TimeHighWater:          normalizeStoredTime(snap.Meta.LastTimeHighWater),
		CreatedAt:              normalizeStoredTime(now),
	}
	buf, _, err := encodeFileWitnessFrame(fileWitnessFrame{Kind: fileWitnessKindGenesis, Genesis: &g})
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(dir, fileWitnessLogName, fileWitnessTmpName, buf); err != nil {
		return nil, err
	}
	if err := w.saveStatus(&fileWitnessState{genesis: g}, false); err != nil {
		return nil, err
	}
	w.witnessID = g.WitnessID
	return w, nil
}

// OpenFileWitness opens an enrolled witness, re-qualifies its location, and
// validates the whole log. Missing, insecure, non-independent, torn, or
// corrupt witnesses are errors.
func OpenFileWitness(opts FileWitnessOptions) (*FileWitness, error) {
	return OpenFileWitnessContext(context.Background(), opts)
}

// OpenFileWitnessContext observes the caller's deadline while waiting for a writer.
func OpenFileWitnessContext(ctx context.Context, opts FileWitnessOptions) (*FileWitness, error) {
	dir, err := cleanWitnessDir(opts.Dir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: directory %s", ErrWitnessMissing, dir)
	}
	opts.Dir = dir
	indep, err := checkWitnessLocation(opts)
	if err != nil {
		return nil, err
	}
	w := newFileWitness(opts, indep)
	unlock, err := w.lockFile(ctx, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := w.loadLocked()
	if err != nil {
		return nil, err
	}
	w.witnessID = st.genesis.WitnessID
	return w, nil
}

func newFileWitness(opts FileWitnessOptions, indep WitnessIndependence) *FileWitness {
	return &FileWitness{
		mu:       make(chan struct{}, 1),
		dir:      opts.Dir,
		logPath:  filepath.Join(opts.Dir, fileWitnessLogName),
		lockPath: filepath.Join(opts.Dir, fileWitnessLockName),
		opts:     opts,
		indep:    indep,
	}
}

func cleanWitnessDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", fmt.Errorf("%w: no witness directory configured", ErrWitnessMissing)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("witness directory %q must be absolute", dir)
	}
	return filepath.Clean(dir), nil
}

// ID returns the witness identity minted at enrollment.
func (w *FileWitness) ID() string { return w.witnessID }

// Dir returns the witness directory.
func (w *FileWitness) Dir() string { return w.dir }

// Independence returns how the witness location was qualified at open.
func (w *FileWitness) Independence() WitnessIndependence { return w.indep }

// AppendCommit validates rec against the on-disk frontier, appends one frame,
// and fsyncs before returning. Concurrent appenders (other processes included)
// are serialized by an exclusive flock.
func (w *FileWitness) AppendCommit(ctx context.Context, rec WitnessCommitRecord) (WitnessAttestation, error) {
	att, finish, err := w.prepareCommit(ctx, rec, false)
	if err != nil {
		return WitnessAttestation{}, err
	}
	return att, finish(true)
}

func (w *FileWitness) acquire(ctx context.Context, exclusive bool) (func(), error) {
	ctx, cancel := witnessLockContext(ctx)
	defer cancel()
	select {
	case w.mu <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if w.poisoned != nil {
		err := w.poisoned
		<-w.mu
		return nil, err
	}
	unlock, err := w.lockFile(ctx, exclusive)
	if err != nil {
		<-w.mu
		return nil, err
	}
	return func() { unlock(); <-w.mu }, nil
}

func (w *FileWitness) prepareCommit(ctx context.Context, rec WitnessCommitRecord, release bool) (_ WitnessAttestation, finish func(bool) error, _ error) {
	unlock, err := w.acquire(ctx, true)
	if err != nil {
		return WitnessAttestation{}, nil, err
	}
	defer func() {
		if finish == nil {
			unlock()
		}
	}()
	st, err := w.loadLocked()
	if err != nil {
		return WitnessAttestation{}, nil, err
	}
	if st.pending && !(release && rec.FenceTerm > st.fenceTerm) {
		return WitnessAttestation{}, nil, ErrWitnessUncertain
	}
	rec.CommittedAt = normalizeStoredTime(rec.CommittedAt)
	if err := st.validateNext(rec); err != nil {
		return WitnessAttestation{}, nil, fmt.Errorf("%w: %v", ErrWitnessRejected, err)
	}
	cp := rec
	buf, _, err := encodeFileWitnessFrame(fileWitnessFrame{
		Kind:            fileWitnessKindCommit,
		Seq:             st.nextSeq,
		PrevFrameDigest: st.lastDigest,
		Commit:          &cp,
	})
	if err != nil {
		return WitnessAttestation{}, nil, err
	}
	if err := w.saveStatus(st, true); err != nil {
		return WitnessAttestation{}, nil, err
	}
	if err := w.appendDurable(buf, st); err != nil {
		w.poisoned = fmt.Errorf("%w: %v", ErrWitnessUncertain, err)
		return WitnessAttestation{}, nil, w.poisoned
	}
	st.apply(rec)
	st.size += int64(len(buf))
	finish = func(committed bool) error {
		defer unlock()
		if !committed {
			return nil
		} // retain durable pending marker
		if err := w.saveStatus(st, false); err != nil {
			return fmt.Errorf("%w: confirm storage commit: %v", ErrWitnessUncertain, err)
		}
		if w.shouldCompact(st) {
			_ = w.compactLocked(st, w.retain())
		}
		return nil
	}
	return WitnessAttestation{
		CommitPos:      rec.CommitPos,
		StateRoot:      rec.NewStateRoot,
		Epoch:          rec.Epoch,
		FenceTerm:      rec.FenceTerm,
		QuorumVerified: true,
		CommittedAt:    rec.CommittedAt,
	}, finish, nil
}

// appendDurable writes buf at the end of the exact log inode st validated and
// fsyncs it.
func (w *FileWitness) appendDurable(buf []byte, st *fileWitnessState) error {
	f, err := openNoFollow(w.logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("open witness log for append: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat witness log: %w", err)
	}
	if st.file == nil || !os.SameFile(fi, st.file) || fi.Size() != st.size {
		_ = f.Close()
		return fmt.Errorf("witness log changed under lock (size %d, want %d)", fi.Size(), st.size)
	}
	n, err := f.Write(buf)
	if err == nil && n != len(buf) {
		err = fmt.Errorf("short witness write %d/%d", n, len(buf))
	}
	if err == nil && w.testHooks.afterWrite != nil {
		err = w.testHooks.afterWrite()
	}
	if err == nil && w.testHooks.beforeSync != nil {
		err = w.testHooks.beforeSync()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = cerr
	}
	return err
}

// ReadBarrier re-reads and validates the log from disk and returns the durable
// frontier with every retained redo entry. A single local witness has no
// peers, so QuorumVerified means "read from fsync'd storage under the witness
// lock after full validation".
func (w *FileWitness) ReadBarrier(ctx context.Context, installationID, historyLineage string) (WitnessFrontier, error) {
	unlock, err := w.acquire(ctx, false)
	if err != nil {
		return WitnessFrontier{}, err
	}
	defer unlock()
	st, err := w.loadLocked()
	if err != nil {
		return WitnessFrontier{}, err
	}
	g := st.genesis
	if installationID != g.InstallationID || historyLineage != g.HistoryLineage {
		return WitnessFrontier{}, fmt.Errorf("%w: storage %s/%s, witness %s/%s",
			ErrWitnessForeign, installationID, historyLineage, g.InstallationID, g.HistoryLineage)
	}
	entries := make([]WitnessCommitRecord, len(st.entries))
	for i, e := range st.entries {
		cp := e
		cp.RedoSnapshotJSON = append([]byte(nil), e.RedoSnapshotJSON...)
		entries[i] = cp
	}
	return WitnessFrontier{
		InstallationID:         g.InstallationID,
		HistoryLineage:         g.HistoryLineage,
		Epoch:                  g.Epoch,
		FenceTerm:              st.fenceTerm,
		FrontierPos:            st.latestPos(),
		FrontierStateRoot:      st.latestRoot(),
		PendingConfirmation:    st.pending,
		CheckpointPos:          g.CheckpointPos,
		CheckpointRoot:         g.CheckpointRoot,
		CheckpointSnapshotJSON: append([]byte(nil), g.CheckpointSnapshotJSON...),
		RedoEntries:            entries,
		TimeHighWater:          st.timeHighWater,
		QuorumVerified:         true,
		NoConcurrentOldWriters: true,
	}, nil
}

// Compact rewrites the log as a new-generation genesis checkpoint keeping the
// last retain commits replayable (retain <= 0 keeps none). The frontier, fence
// term, and time high-water are preserved exactly; only redo older than the
// retained window is dropped (storage restored to before the checkpoint then
// fails closed).
func (w *FileWitness) Compact(ctx context.Context, retain int) error {
	unlock, err := w.acquire(ctx, true)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := w.loadLocked()
	if err != nil {
		return err
	}
	if st.pending {
		return ErrWitnessUncertain
	}
	return w.compactLocked(st, max(retain, 0))
}

func (w *FileWitness) shouldCompact(st *fileWitnessState) bool {
	limit := w.opts.CompactAboveBytes
	if limit < 0 {
		return false
	}
	if limit == 0 {
		limit = defaultWitnessCompactAbove
	}
	return st.size > limit && len(st.entries) > w.retain()
}

func (w *FileWitness) retain() int {
	if w.opts.RetainEntries > 0 {
		return w.opts.RetainEntries
	}
	return defaultWitnessRetain
}

func (w *FileWitness) compactLocked(st *fileWitnessState, keep int) error {
	if len(st.entries) <= keep {
		return nil
	}
	cut := len(st.entries) - keep
	base := st.entries[cut-1]
	baseSnap, err := UnmarshalSnapshot(base.RedoSnapshotJSON)
	if err != nil {
		return fmt.Errorf("%w: decode compaction base: %v", ErrWitnessCorrupt, err)
	}
	baseRaw, err := MarshalSnapshotDeterministic(baseSnap)
	if err != nil {
		return err
	}
	if SHA256Digest(baseRaw) != base.NewStateRoot {
		return fmt.Errorf("%w: compaction base root mismatch at pos %d", ErrWitnessCorrupt, base.CommitPos)
	}
	// The retained window must still validate from the new checkpoint, and the
	// fence term / clock floors of the dropped prefix carry forward.
	fence := st.genesis.FenceTerm
	hw := st.genesis.TimeHighWater
	for _, e := range st.entries[:cut] {
		fence = max(fence, e.FenceTerm)
		if e.CommittedAt.After(hw) {
			hw = e.CommittedAt
		}
	}
	g := st.genesis
	g.Generation++
	g.FenceTerm = fence
	g.CheckpointPos = base.CommitPos
	g.CheckpointRoot = base.NewStateRoot
	g.CheckpointSnapshotJSON = baseRaw
	g.TimeHighWater = hw
	var out bytes.Buffer
	frame, digest, err := encodeFileWitnessFrame(fileWitnessFrame{Kind: fileWitnessKindGenesis, Genesis: &g})
	if err != nil {
		return err
	}
	out.Write(frame)
	for i, e := range st.entries[cut:] {
		cp := e
		frame, digest, err = encodeFileWitnessFrame(fileWitnessFrame{
			Kind:            fileWitnessKindCommit,
			Seq:             uint64(i + 1),
			PrevFrameDigest: digest,
			Commit:          &cp,
		})
		if err != nil {
			return err
		}
		out.Write(frame)
	}
	// Prove the rewritten log validates to the same frontier before it
	// replaces the current one.
	check, err := parseFileWitnessLog(out.Bytes())
	if err != nil {
		return err
	}
	if check.latestPos() != st.latestPos() || check.latestRoot() != st.latestRoot() ||
		check.fenceTerm != st.fenceTerm || !check.timeHighWater.Equal(st.timeHighWater) {
		return fmt.Errorf("%w: compaction would move the frontier", ErrWitnessCorrupt)
	}
	return writeFileAtomic(w.dir, fileWitnessLogName, fileWitnessTmpName, out.Bytes())
}

// loadLocked reads and validates the full log. The caller holds the flock.
func (w *FileWitness) loadLocked() (*fileWitnessState, error) {
	if _, err := checkWitnessLocation(w.opts); err != nil {
		return nil, err
	}
	f, err := openNoFollow(w.logPath, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrWitnessMissing, w.logPath)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: open witness log: %v", ErrWitnessInsecure, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat witness log: %w", err)
	}
	if err := checkWitnessFileInfo(w.logPath, fi); err != nil {
		return nil, err
	}
	// A previous process may have died after write but before fsync. Never
	// certify page-cache bytes (or a pending compaction rename) as durable.
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := syncDir(w.dir); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read witness log: %w", err)
	}
	st, err := parseFileWitnessLog(raw)
	if err != nil {
		return nil, err
	}
	st.file = fi
	if err := w.readStatus(st); err != nil {
		return nil, err
	}
	if w.witnessID != "" && st.genesis.WitnessID != w.witnessID {
		return nil, fmt.Errorf("%w: witness id changed from %s to %s", ErrWitnessForeign, w.witnessID, st.genesis.WitnessID)
	}
	return st, nil
}

func encodeFileWitnessFrame(f fileWitnessFrame) ([]byte, string, error) {
	payload, err := marshalNoEscape(f)
	if err != nil {
		return nil, "", fmt.Errorf("encode witness frame: %w", err)
	}
	if len(payload) > fileWitnessMaxFrame {
		return nil, "", fmt.Errorf("witness frame too large (%d bytes)", len(payload))
	}
	buf := make([]byte, fileWitnessHdrLen+len(payload))
	copy(buf, fileWitnessMagic)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(payload)))
	binary.BigEndian.PutUint32(buf[8:12], crc32.Checksum(payload, fileWitnessCRC))
	copy(buf[fileWitnessHdrLen:], payload)
	sum := sha256.Sum256(payload)
	return buf, hex.EncodeToString(sum[:]), nil
}

// parseFileWitnessLog validates framing, checksums, the frame chain, and every
// commit against the frontier it extends. Any trailing partial frame is
// ErrWitnessCorrupt.
func parseFileWitnessLog(raw []byte) (*fileWitnessState, error) {
	st := &fileWitnessState{size: int64(len(raw))}
	off := 0
	for off < len(raw) {
		if len(raw)-off < fileWitnessHdrLen {
			return nil, fmt.Errorf("%w: torn frame header at offset %d", ErrWitnessCorrupt, off)
		}
		hdr := raw[off : off+fileWitnessHdrLen]
		if string(hdr[:4]) != fileWitnessMagic {
			return nil, fmt.Errorf("%w: bad frame magic at offset %d", ErrWitnessCorrupt, off)
		}
		n := int(binary.BigEndian.Uint32(hdr[4:8]))
		if n <= 0 || n > fileWitnessMaxFrame {
			return nil, fmt.Errorf("%w: bad frame length %d at offset %d", ErrWitnessCorrupt, n, off)
		}
		if len(raw)-off-fileWitnessHdrLen < n {
			return nil, fmt.Errorf("%w: torn frame at offset %d (want %d bytes)", ErrWitnessCorrupt, off, n)
		}
		payload := raw[off+fileWitnessHdrLen : off+fileWitnessHdrLen+n]
		if crc32.Checksum(payload, fileWitnessCRC) != binary.BigEndian.Uint32(hdr[8:12]) {
			return nil, fmt.Errorf("%w: checksum mismatch at offset %d", ErrWitnessCorrupt, off)
		}
		var f fileWitnessFrame
		dec := json.NewDecoder(bytes.NewReader(payload))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil || dec.Decode(&struct{}{}) != io.EOF {
			return nil, fmt.Errorf("%w: invalid frame JSON at offset %d", ErrWitnessCorrupt, off)
		}
		if f.Seq != st.nextSeq || f.PrevFrameDigest != st.lastDigest {
			return nil, fmt.Errorf("%w: frame chain broken at seq %d (offset %d)", ErrWitnessCorrupt, f.Seq, off)
		}
		if err := st.applyFrame(f); err != nil {
			return nil, fmt.Errorf("%w: seq %d: %v", ErrWitnessCorrupt, f.Seq, err)
		}
		sum := sha256.Sum256(payload)
		st.lastDigest = hex.EncodeToString(sum[:])
		st.nextSeq++
		off += fileWitnessHdrLen + n
	}
	if st.nextSeq == 0 {
		return nil, fmt.Errorf("%w: empty witness log", ErrWitnessCorrupt)
	}
	return st, nil
}

func (s *fileWitnessState) applyFrame(f fileWitnessFrame) error {
	if f.Seq == 0 {
		if f.Kind != fileWitnessKindGenesis || f.Genesis == nil || f.Commit != nil {
			return errors.New("first frame must be a genesis checkpoint")
		}
		g := *f.Genesis
		if g.Format != fileWitnessFormat {
			return fmt.Errorf("unsupported witness format %d", g.Format)
		}
		if g.WitnessID == "" || !ValidateIdentifier(g.InstallationID) || g.HistoryLineage == "" {
			return errors.New("genesis is missing witness, installation, or lineage identity")
		}
		if SHA256Digest(g.CheckpointSnapshotJSON) != g.CheckpointRoot {
			return errors.New("genesis checkpoint root does not match its snapshot")
		}
		snap, err := UnmarshalSnapshot(g.CheckpointSnapshotJSON)
		if err != nil {
			return fmt.Errorf("decode genesis checkpoint: %v", err)
		}
		if m := snap.Meta; m.InstallationID != g.InstallationID || m.HistoryLineage != g.HistoryLineage ||
			m.Epoch != g.Epoch || m.CommitPos != g.CheckpointPos || m.FenceTerm != g.FenceTerm || !m.LastTimeHighWater.Equal(g.TimeHighWater) {
			return errors.New("genesis checkpoint snapshot does not match its header")
		}
		s.genesis = g
		s.fenceTerm = g.FenceTerm
		s.timeHighWater = g.TimeHighWater
		return nil
	}
	if f.Kind != fileWitnessKindCommit || f.Commit == nil || f.Genesis != nil {
		return errors.New("frame after genesis must be a commit")
	}
	if err := s.validateNext(*f.Commit); err != nil {
		return err
	}
	s.apply(*f.Commit)
	return nil
}

// writeFileAtomic writes data to dir/tmpName, fsyncs it, renames it over
// dir/name, and fsyncs dir so either the old or new file survives a crash.
func writeFileAtomic(dir, name, tmpName string, data []byte) error {
	tmp := filepath.Join(dir, tmpName)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clear stale witness temp file: %w", err)
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create witness temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write witness temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync witness temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close witness temp file: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return fmt.Errorf("install witness log: %w", err)
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open witness dir for fsync: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync witness dir: %w", err)
	}
	return nil
}

// checkWitnessLocation qualifies dir: it must exist, be a real directory owned
// by this identity with no group/other access, sit under ancestors that no
// other identity can rewrite, and be neither inside nor around (nor, unless
// overridden, on the same device as) any protected path.
func checkWitnessLocation(opts FileWitnessOptions) (WitnessIndependence, error) {
	dir := opts.Dir
	indep := WitnessIndependence{Dir: dir}
	real, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return indep, fmt.Errorf("%w: directory %s", ErrWitnessMissing, dir)
	}
	if err != nil {
		return indep, fmt.Errorf("resolve witness dir: %w", err)
	}
	if real != dir {
		return indep, fmt.Errorf("%w: witness dir %s resolves through a symlink to %s", ErrWitnessInsecure, dir, real)
	}
	if err := checkOwnerOnlyDir(dir); err != nil {
		return indep, err
	}
	if err := checkSecureAncestors(filepath.Dir(dir)); err != nil {
		return indep, err
	}
	indep.OwnerOnly = true
	dirDev, err := pathDevice(dir)
	if err != nil {
		return indep, err
	}
	var protected []string
	for _, p := range opts.ProtectedPaths {
		if strings.TrimSpace(p) != "" {
			protected = append(protected, p)
		}
	}
	if len(protected) == 0 {
		return indep, fmt.Errorf("%w: no protected data directory supplied to qualify against", ErrWitnessNotIndependent)
	}
	sameDevice := false
	for _, p := range protected {
		rp, err := filepath.EvalSymlinks(filepath.Clean(p))
		if err != nil {
			return indep, fmt.Errorf("%w: cannot resolve protected path %s: %v", ErrWitnessNotIndependent, p, err)
		}
		indep.ProtectedPaths = append(indep.ProtectedPaths, rp)
		if pathWithin(rp, dir) || pathWithin(dir, rp) {
			return indep, fmt.Errorf("%w: witness %s overlaps protected path %s", ErrWitnessNotIndependent, dir, rp)
		}
		pDev, err := pathDevice(rp)
		if err != nil {
			return indep, err
		}
		if pDev == dirDev {
			sameDevice = true
		}
	}
	if sameDevice && !opts.AllowSameDevice {
		return indep, fmt.Errorf("%w: witness %s is on the same device as a protected path", ErrWitnessNotIndependent, dir)
	}
	indep.SeparateDevice = !sameDevice
	indep.SameDeviceOverride = sameDevice
	return indep, nil
}

// pathWithin reports whether child is parent or lies beneath it.
func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// prequalifyWitnessDir checks a witness directory that may not exist yet: its
// parent must exist without symlinks under trusted ancestors, and the planned
// path must not overlap a protected path or (unless overridden) share its
// device, since a new directory inherits its parent's device.
func prequalifyWitnessDir(dir string, opts FileWitnessOptions) error {
	parent := filepath.Dir(dir)
	real, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fmt.Errorf("resolve witness parent %s: %w", parent, err)
	}
	if real != parent {
		return fmt.Errorf("%w: witness parent %s resolves through a symlink to %s", ErrWitnessInsecure, parent, real)
	}
	if err := checkSecureAncestors(parent); err != nil {
		return err
	}
	parentDev, err := pathDevice(parent)
	if err != nil {
		return err
	}
	seen := 0
	for _, p := range opts.ProtectedPaths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		seen++
		rp, err := filepath.EvalSymlinks(filepath.Clean(p))
		if err != nil {
			return fmt.Errorf("%w: cannot resolve protected path %s: %v", ErrWitnessNotIndependent, p, err)
		}
		if pathWithin(rp, dir) || pathWithin(dir, rp) {
			return fmt.Errorf("%w: witness %s overlaps protected path %s", ErrWitnessNotIndependent, dir, rp)
		}
		pDev, err := pathDevice(rp)
		if err != nil {
			return err
		}
		if pDev == parentDev && !opts.AllowSameDevice {
			return fmt.Errorf("%w: witness parent %s is on the same device as protected path %s", ErrWitnessNotIndependent, parent, rp)
		}
	}
	if seen == 0 {
		return fmt.Errorf("%w: no protected data directory supplied to qualify against", ErrWitnessNotIndependent)
	}
	return nil
}

func checkWitnessFileInfo(path string, fi fs.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrWitnessInsecure, path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s has mode %04o (want owner-only)", ErrWitnessInsecure, path, fi.Mode().Perm())
	}
	return checkOwnedByUs(path, fi)
}

func checkOwnerOnlyDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat witness dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrWitnessInsecure, dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %s has mode %04o (want 0700)", ErrWitnessInsecure, dir, fi.Mode().Perm())
	}
	return checkOwnedByUs(dir, fi)
}

// checkSecureAncestors walks to the root requiring each ancestor to be owned
// by this identity or root and to be non-writable by group/other unless it is
// sticky (so another identity cannot rename or replace the witness dir).
func checkSecureAncestors(dir string) error {
	for {
		fi, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("stat witness ancestor %s: %w", dir, err)
		}
		if err := checkTrustedAncestor(dir, fi); err != nil {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}
