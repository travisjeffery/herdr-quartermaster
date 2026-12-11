package waitauthority

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fileWitnessFixture is an isolated witness directory plus a sibling directory
// standing in for PGDATA. Both live in t.TempDir() (same device), so tests opt
// in to AllowSameDevice explicitly; independence itself is covered separately.
type fileWitnessFixture struct {
	root      string
	dir       string
	protected string
	now       time.Time
	clock     *FixedClock
	store     *MemoryStore
}

func newFileWitnessFixture(t *testing.T) *fileWitnessFixture {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(root, "pgdata")
	if err := os.Mkdir(protected, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	snap := NewStateSnapshot(InstallationMeta{
		InstallationID:    "inst-fw-0001",
		HistoryLineage:    "lin-fw-0001",
		Mode:              AuthorityGradeAuthoritativeV2,
		MinVersion:        ProtocolVersion,
		Epoch:             1,
		FenceTerm:         1,
		Barrier:           BarrierActive,
		LastTimeHighWater: now,
	})
	return &fileWitnessFixture{
		root:      root,
		dir:       filepath.Join(root, "witness"),
		protected: protected,
		now:       now,
		clock:     NewFixedClock(now),
		store:     NewMemoryStore(snap),
	}
}

func (f *fileWitnessFixture) opts() FileWitnessOptions {
	return FileWitnessOptions{Dir: f.dir, ProtectedPaths: []string{f.protected}, AllowSameDevice: true}
}

func (f *fileWitnessFixture) logPath() string { return filepath.Join(f.dir, fileWitnessLogName) }

func (f *fileWitnessFixture) enroll(t *testing.T) *FileWitness {
	t.Helper()
	w, err := InitFileWitness(f.opts(), f.store.Snapshot(), f.now)
	if err != nil {
		t.Fatalf("InitFileWitness: %v", err)
	}
	return w
}

func (f *fileWitnessFixture) engine(t *testing.T, w Witness) *Engine {
	t.Helper()
	e, err := NewEngine(EngineConfig{}, f.store, w, f.clock)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return e
}

// closeTasks seals n direct closes, advancing the clock one second each.
func (f *fileWitnessFixture) closeTasks(t *testing.T, e *Engine, prefix string, n int) {
	t.Helper()
	for i := range n {
		f.now = f.now.Add(time.Second)
		f.clock.Set(f.now)
		if _, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{
			TaskID: fmt.Sprintf("%s-%d", prefix, i), Incarnation: 1, Operator: true, Actor: "op", Reason: "done",
		}); perr != nil {
			t.Fatalf("CommitDirectClose %s-%d: %v", prefix, i, perr)
		}
	}
}

func TestFileWitnessSealsDirectClosesDurablyAcrossReopen(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	if perr := e.RecordWitnessEnrollment(context.Background(), w.ID(), "op"); perr != nil {
		t.Fatalf("RecordWitnessEnrollment: %v", perr)
	}
	f.closeTasks(t, e, "task", 3)

	snap := f.store.Snapshot()
	if snap.Meta.CommitPos != 4 || len(snap.DirectCloses) != 3 {
		t.Fatalf("store after closes: commit_pos=%d direct_closes=%d, want 4/3", snap.Meta.CommitPos, len(snap.DirectCloses))
	}
	if got := EnrolledWitnessID(snap); got != w.ID() {
		t.Fatalf("EnrolledWitnessID = %q, want %q", got, w.ID())
	}
	rec := snap.DirectCloses[DirectCloseKey("task-1", 1)]
	if rec == nil || rec.CommitPos != 3 || rec.FenceTerm != 1 || rec.CloseMode != DirectCloseModeOperator {
		t.Fatalf("sealed record = %+v, want commit_pos 3, fence 1, operator mode", rec)
	}

	// A fresh handle (a new process) reads the same durable frontier.
	w2, err := OpenFileWitness(f.opts())
	if err != nil {
		t.Fatalf("OpenFileWitness: %v", err)
	}
	if w2.ID() != w.ID() {
		t.Fatalf("reopened witness id %q != %q", w2.ID(), w.ID())
	}
	fr, err := w2.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
	if err != nil {
		t.Fatalf("ReadBarrier: %v", err)
	}
	if fr.FrontierPos != 4 || fr.FrontierStateRoot != ComputeStateRoot(snap) || len(fr.RedoEntries) != 4 {
		t.Fatalf("frontier = pos %d root %s entries %d; want 4 %s 4", fr.FrontierPos, fr.FrontierStateRoot, len(fr.RedoEntries), ComputeStateRoot(snap))
	}
	if res := f.engine(t, w2).CheckContinuity(context.Background()); !res.Verified() {
		t.Fatalf("CheckContinuity = %+v, want verified", res)
	}

	// The same incarnation cannot be closed twice.
	if _, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "task-0", Incarnation: 1, Operator: true}); perr == nil || perr.Code != CodeInvalidTransition {
		t.Fatalf("duplicate close err = %v, want invalid_transition", perr)
	}
	// Re-enrollment of an enrolled installation is refused, and an enrollment
	// naming a witness other than the sealing one is rejected outright.
	if perr := e.RecordWitnessEnrollment(context.Background(), w.ID(), "op"); perr == nil || perr.Code != CodeInvalidTransition {
		t.Fatalf("second enrollment err = %v, want invalid_transition", perr)
	}
	if perr := e.RecordWitnessEnrollment(context.Background(), "wit-other", "op"); perr == nil || perr.Code != CodeInvalidRequest {
		t.Fatalf("mismatched enrollment err = %v, want invalid_request", perr)
	}
}

func TestFileWitnessEnrollmentIsExplicitAndOneShot(t *testing.T) {
	f := newFileWitnessFixture(t)
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessMissing) {
		t.Fatalf("open before enrollment err = %v, want ErrWitnessMissing", err)
	}
	if err := os.Mkdir(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessMissing) {
		t.Fatalf("open of empty dir err = %v, want ErrWitnessMissing", err)
	}
	f.enroll(t)
	if _, err := InitFileWitness(f.opts(), f.store.Snapshot(), f.now); !errors.Is(err, ErrWitnessExists) {
		t.Fatalf("second InitFileWitness err = %v, want ErrWitnessExists", err)
	}
	if err := os.Remove(f.logPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessMissing) {
		t.Fatalf("open after log loss err = %v, want ErrWitnessMissing", err)
	}
	if _, err := OpenFileWitness(FileWitnessOptions{Dir: "relative/dir", ProtectedPaths: []string{f.protected}}); err == nil {
		t.Fatal("relative witness dir accepted")
	}
	if _, err := OpenFileWitness(FileWitnessOptions{ProtectedPaths: []string{f.protected}}); !errors.Is(err, ErrWitnessMissing) {
		t.Fatalf("unconfigured dir err = %v, want ErrWitnessMissing", err)
	}
}

func TestFileWitnessWithoutWitnessRefusesDirectClose(t *testing.T) {
	f := newFileWitnessFixture(t)
	e := f.engine(t, nil)
	_, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "t-1", Incarnation: 1, Operator: true})
	if perr == nil || perr.Code != CodeUnavailable {
		t.Fatalf("close without witness = %v, want 503 unavailable", perr)
	}
	if got := f.store.Snapshot().Meta.CommitPos; got != 0 {
		t.Fatalf("commit_pos advanced to %d without a witness", got)
	}
	for _, bad := range []DirectCloseRequest{{TaskID: "", Incarnation: 1}, {TaskID: "a b", Incarnation: 1}, {TaskID: "t#1", Incarnation: 1}, {TaskID: "t", Incarnation: 0}} {
		if _, perr := f.engine(t, f.enroll2(t)).CommitDirectClose(context.Background(), bad); perr == nil || perr.Code != CodeInvalidRequest {
			t.Fatalf("CommitDirectClose(%+v) = %v, want invalid_request", bad, perr)
		}
	}
}

// enroll2 enrolls once per fixture and reopens afterwards.
func (f *fileWitnessFixture) enroll2(t *testing.T) *FileWitness {
	t.Helper()
	if _, err := os.Stat(f.logPath()); err == nil {
		w, err := OpenFileWitness(f.opts())
		if err != nil {
			t.Fatalf("OpenFileWitness: %v", err)
		}
		return w
	}
	return f.enroll(t)
}

func TestFileWitnessTornTailFailsClosed(t *testing.T) {
	f := newFileWitnessFixture(t)
	e := f.engine(t, f.enroll(t))
	f.closeTasks(t, e, "torn", 2)
	full, err := os.ReadFile(f.logPath())
	if err != nil {
		t.Fatal(err)
	}
	st, err := parseFileWitnessLog(full)
	if err != nil {
		t.Fatalf("intact log: %v", err)
	}
	lastFrame := frameOffsets(t, full)
	lastStart := lastFrame[len(lastFrame)-1]
	// Every proper prefix that cuts into the last frame (a crash mid-append)
	// and every partial extra header fails closed; nothing is truncated away.
	cuts := []int{1, 4, fileWitnessHdrLen - 1, fileWitnessHdrLen, fileWitnessHdrLen + 1, (len(full) - lastStart) / 2, len(full) - lastStart - 1}
	for _, c := range cuts {
		torn := full[:len(full)-c]
		if err := os.WriteFile(f.logPath(), torn, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessCorrupt) {
			t.Fatalf("cut %d bytes: open err = %v, want ErrWitnessCorrupt", c, err)
		}
		if got, _ := os.ReadFile(f.logPath()); len(got) != len(torn) {
			t.Fatalf("cut %d: witness log was rewritten (%d -> %d bytes)", c, len(torn), len(got))
		}
	}
	for _, tail := range [][]byte{[]byte("Q"), []byte(fileWitnessMagic), append([]byte(fileWitnessMagic), 0, 0, 0, 9, 1, 2, 3, 4)} {
		if err := os.WriteFile(f.logPath(), append(append([]byte(nil), full...), tail...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessCorrupt) {
			t.Fatalf("partial trailing frame %q: err = %v, want ErrWitnessCorrupt", tail, err)
		}
	}
	// Restoring the intact bytes reopens to the original frontier.
	if err := os.WriteFile(f.logPath(), full, 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := OpenFileWitness(f.opts())
	if err != nil {
		t.Fatalf("reopen intact: %v", err)
	}
	fr, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
	if err != nil || fr.FrontierPos != st.latestPos() {
		t.Fatalf("intact frontier = %d, %v; want %d", fr.FrontierPos, err, st.latestPos())
	}
}

func frameOffsets(t *testing.T, raw []byte) []int {
	t.Helper()
	var offs []int
	for off := 0; off < len(raw); {
		offs = append(offs, off)
		n := int(binary.BigEndian.Uint32(raw[off+4 : off+8]))
		off += fileWitnessHdrLen + n
	}
	return offs
}

// reframe rewrites payload with a valid header and CRC so only semantic
// validation can catch the edit.
func reframe(payload []byte) []byte {
	buf := make([]byte, fileWitnessHdrLen+len(payload))
	copy(buf, fileWitnessMagic)
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(payload)))
	binary.BigEndian.PutUint32(buf[8:12], crc32.Checksum(payload, fileWitnessCRC))
	copy(buf[fileWitnessHdrLen:], payload)
	return buf
}

func TestFileWitnessCorruptionAndSplicingFailClosed(t *testing.T) {
	f := newFileWitnessFixture(t)
	e := f.engine(t, f.enroll(t))
	f.closeTasks(t, e, "corrupt", 3)
	full, err := os.ReadFile(f.logPath())
	if err != nil {
		t.Fatal(err)
	}
	offs := append(frameOffsets(t, full), len(full))
	frame := func(i int) []byte { return full[offs[i]:offs[i+1]] }

	cases := map[string][]byte{}
	flipped := append([]byte(nil), full...)
	flipped[offs[2]+fileWitnessHdrLen+20] ^= 0x01
	cases["bit flip"] = flipped

	var dropped []byte
	dropped = append(dropped, frame(0)...)
	dropped = append(dropped, frame(1)...)
	dropped = append(dropped, frame(3)...)
	cases["deleted middle frame"] = dropped

	var swapped []byte
	swapped = append(swapped, frame(0)...)
	swapped = append(swapped, frame(2)...)
	swapped = append(swapped, frame(1)...)
	swapped = append(swapped, frame(3)...)
	cases["reordered frames"] = swapped

	// Re-checksummed edits that change history must still be rejected.
	p := append([]byte(nil), frame(2)[fileWitnessHdrLen:]...)
	edited := strings.Replace(string(p), `"operation":"task.close.direct"`, `"operation":"task.close.forged"`, 1)
	if edited == string(p) {
		t.Fatal("fixture frame lacks the operation field")
	}
	var forged []byte
	forged = append(forged, frame(0)...)
	forged = append(forged, frame(1)...)
	forged = append(forged, reframe([]byte(edited))...)
	forged = append(forged, frame(3)...)
	cases["re-checksummed forged frame"] = forged

	cases["empty"] = []byte{}
	cases["genesis only from another log"] = append(append([]byte(nil), frame(1)...), frame(2)...)

	for name, raw := range cases {
		if err := os.WriteFile(f.logPath(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessCorrupt) {
			t.Fatalf("%s: open err = %v, want ErrWitnessCorrupt", name, err)
		}
	}
}

func TestFileWitnessForeignInstallationFailsClosed(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	if _, err := w.ReadBarrier(context.Background(), "inst-other", "lin-fw-0001"); !errors.Is(err, ErrWitnessForeign) {
		t.Fatalf("ReadBarrier foreign installation err = %v, want ErrWitnessForeign", err)
	}
	other := NewStateSnapshot(InstallationMeta{
		InstallationID: "inst-other", HistoryLineage: "lin-other", Epoch: 1, FenceTerm: 1,
		Mode: AuthorityGradeAuthoritativeV2, MinVersion: ProtocolVersion, Barrier: BarrierActive,
	})
	e := f.engine(t, w)
	f.store.ReplaceStateForFaultInjection(other)
	res := e.CheckContinuity(context.Background())
	if res.Status != ContinuityForeign {
		t.Fatalf("CheckContinuity with foreign storage = %+v, want foreign", res)
	}
	if _, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "x", Incarnation: 1, Operator: true}); perr == nil || perr.Code != CodeUnavailable {
		t.Fatalf("close against foreign witness = %v, want STOPPED", perr)
	}
	if got := f.store.Snapshot().Meta.Barrier; got != BarrierStopped {
		t.Fatalf("barrier after foreign append = %s, want stopped", got)
	}
}

func TestFileWitnessUncertainAppendPoisonsAndStops(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	f.closeTasks(t, e, "ok", 1)

	// The frame reaches the file but fsync fails: the outcome is uncertain.
	w.testHooks.beforeSync = func() error { return syscall.EIO }
	f.now = f.now.Add(time.Second)
	f.clock.Set(f.now)
	_, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "uncertain", Incarnation: 1, Operator: true})
	if perr == nil || perr.Code != CodeUnavailable {
		t.Fatalf("close with failing fsync = %v, want STOPPED", perr)
	}
	snap := f.store.Snapshot()
	if snap.Meta.Barrier != BarrierStopped || snap.Meta.CommitPos != 1 || len(snap.DirectCloses) != 1 {
		t.Fatalf("storage after uncertain append: barrier=%s pos=%d closes=%d; want stopped/1/1",
			snap.Meta.Barrier, snap.Meta.CommitPos, len(snap.DirectCloses))
	}
	w.testHooks.beforeSync = nil
	if _, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001"); !errors.Is(err, ErrWitnessUncertain) {
		t.Fatalf("poisoned handle ReadBarrier err = %v, want ErrWitnessUncertain", err)
	}
	if _, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "after", Incarnation: 1, Operator: true}); perr == nil {
		t.Fatal("close admitted after uncertain append")
	}

	// A new process sees the witness one commit ahead of storage, stays
	// STOPPED, proves continuity by replaying the witnessed redo, and reopens
	// only through an explicit release under a higher fence term.
	w2, err := OpenFileWitness(f.opts())
	if err != nil {
		t.Fatalf("reopen after uncertain append: %v", err)
	}
	e2 := f.engine(t, w2)
	res := e2.CheckContinuity(context.Background())
	if res.Status != ContinuityStopped || res.WitnessFrontierPos != 2 || res.StorageCommitPos != 1 || !res.WitnessRedoReplayable {
		t.Fatalf("CheckContinuity = %+v, want stopped with witness 2 > storage 1 replayable", res)
	}
	if _, perr := e2.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "blocked", Incarnation: 1, Operator: true}); perr == nil || perr.Code != CodeUnavailable {
		t.Fatalf("close while STOPPED = %v, want 503", perr)
	}
	if perr := e2.ReleaseFromStopped(context.Background(), ReleaseRequest{NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "op"}); perr == nil {
		t.Fatal("release admitted before continuity was proved")
	}
	if _, perr := e2.VerifyRestoreContinuity(context.Background()); perr != nil {
		t.Fatalf("VerifyRestoreContinuity: %v", perr)
	}
	snap = f.store.Snapshot()
	if snap.Meta.Barrier != BarrierStopped || !snap.Meta.ContinuityProved || snap.DirectCloses[DirectCloseKey("uncertain", 1)] == nil {
		t.Fatalf("after verify: barrier=%s proved=%v uncertain-close=%v; want stopped/true/replayed",
			snap.Meta.Barrier, snap.Meta.ContinuityProved, snap.DirectCloses[DirectCloseKey("uncertain", 1)] != nil)
	}
	if perr := e2.ReleaseFromStopped(context.Background(), ReleaseRequest{NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "op"}); perr != nil {
		t.Fatalf("ReleaseFromStopped: %v", perr)
	}
	f.closeTasks(t, e2, "released", 1)
	if res := e2.CheckContinuity(context.Background()); !res.Verified() || res.StorageFenceTerm != 2 || res.WitnessFenceTerm != 2 {
		t.Fatalf("after release: %+v, want verified at fence 2", res)
	}
}

func TestFileWitnessRestoreClassificationAndStoppedHold(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	f.closeTasks(t, e, "a", 2)
	older := f.store.Snapshot() // commit_pos 2
	f.closeTasks(t, e, "b", 2)
	latest := f.store.Snapshot() // commit_pos 4

	// Behind with full redo: classified, then proved by replay, still STOPPED.
	f.store.ReplaceStateForFaultInjection(older)
	res := e.CheckContinuity(context.Background())
	if res.Status != ContinuityBehind || res.UncoveredFrom != 3 || res.UncoveredTo != 4 || !res.WitnessRedoReplayable {
		t.Fatalf("behind: %+v", res)
	}
	if _, perr := e.VerifyRestoreContinuity(context.Background()); perr != nil {
		t.Fatalf("VerifyRestoreContinuity(behind): %v", perr)
	}
	got := f.store.Snapshot()
	if got.Meta.CommitPos != 4 || ComputeStateRoot(got) != ComputeStateRoot(latest) || got.Meta.Barrier != BarrierStopped {
		t.Fatalf("after replay: pos %d barrier %s root match %v", got.Meta.CommitPos, got.Meta.Barrier, ComputeStateRoot(got) == ComputeStateRoot(latest))
	}
	if res := e.CheckContinuity(context.Background()); res.Status != ContinuityStopped {
		t.Fatalf("proved but unreleased = %+v, want stopped", res)
	}

	// Ahead of the witness: storage claims a commit the witness never sealed.
	ahead := latest.Clone()
	ahead.Meta.CommitPos = 5
	ahead.Meta.Barrier = BarrierActive
	f.store.ReplaceStateForFaultInjection(ahead)
	if res := e.CheckContinuity(context.Background()); res.Status != ContinuityAhead || res.UncoveredFrom != 5 || res.UncoveredTo != 5 {
		t.Fatalf("ahead: %+v", res)
	}
	if _, perr := e.VerifyRestoreContinuity(context.Background()); perr == nil {
		t.Fatal("VerifyRestoreContinuity accepted storage ahead of the witness")
	}
	if got := f.store.Snapshot().Meta; got.Barrier != BarrierStopped || got.ContinuityProved {
		t.Fatalf("ahead after verify: %+v, want stopped and unproved", got)
	}

	// Same position, different root.
	diverged := latest.Clone()
	diverged.Meta.Barrier = BarrierActive
	diverged.DirectCloses[DirectCloseKey("b-1", 1)].Reason = "rewritten"
	f.store.ReplaceStateForFaultInjection(diverged)
	if res := e.CheckContinuity(context.Background()); res.Status != ContinuityDiverged {
		t.Fatalf("diverged: %+v", res)
	}
}

// rejectReplayStore refuses any transaction that replays witness redo, as a SQL
// store does when a row the redo needs was lost with the restore.
type rejectReplayStore struct{ *MemoryStore }

func (s rejectReplayStore) RunTx(ctx context.Context, fn func(tx StoreTx) error) error {
	return s.MemoryStore.RunTx(ctx, func(tx StoreTx) error {
		if err := fn(tx); err != nil {
			return err
		}
		if mt, ok := tx.(interface{ ReplayedCommits() []WitnessCommitRecord }); ok && len(mt.ReplayedCommits()) > 0 {
			return errors.New("replay rejected by storage")
		}
		return nil
	})
}

func TestVerifyRestoreContinuityLatchesStoppedWhenReplayRejected(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	f.closeTasks(t, f.engine(t, w), "r", 1)
	older := f.store.Snapshot()
	f.closeTasks(t, f.engine(t, w), "s", 1)
	f.store.ReplaceStateForFaultInjection(older)

	e, err := NewEngine(EngineConfig{}, rejectReplayStore{f.store}, w, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := e.VerifyRestoreContinuity(context.Background()); perr == nil {
		t.Fatal("VerifyRestoreContinuity succeeded although storage rejected the replay")
	}
	m := f.store.Snapshot().Meta
	if m.Barrier != BarrierStopped || m.ContinuityProved || m.UncertaintyReason != "redo_replay_rejected_by_storage" {
		t.Fatalf("meta after rejected replay = %+v, want persisted STOPPED, unproved", m)
	}
	if perr := e.ReleaseFromStopped(context.Background(), ReleaseRequest{NewFenceTerm: 9, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true}); perr == nil {
		t.Fatal("release admitted without proved continuity")
	}
}

func TestFileWitnessIndependenceAndPermissions(t *testing.T) {
	f := newFileWitnessFixture(t)
	snap := f.store.Snapshot()
	try := func(o FileWitnessOptions) error {
		_, err := InitFileWitness(o, snap, f.now)
		return err
	}
	inside := filepath.Join(f.protected, "witness")
	if err := try(FileWitnessOptions{Dir: inside, ProtectedPaths: []string{f.protected}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("witness inside PGDATA err = %v, want ErrWitnessNotIndependent", err)
	}
	if err := try(FileWitnessOptions{Dir: f.root, ProtectedPaths: []string{f.protected}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("witness containing PGDATA err = %v, want ErrWitnessNotIndependent", err)
	}
	if err := try(FileWitnessOptions{Dir: f.dir, ProtectedPaths: []string{f.protected}}); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("same-device witness without override err = %v, want ErrWitnessNotIndependent", err)
	}
	if err := try(FileWitnessOptions{Dir: f.dir, AllowSameDevice: true}); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("witness without protected paths err = %v, want ErrWitnessNotIndependent", err)
	}
	if err := try(FileWitnessOptions{Dir: f.dir, ProtectedPaths: []string{filepath.Join(f.root, "absent")}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("unresolvable protected path err = %v, want ErrWitnessNotIndependent", err)
	}

	open := filepath.Join(f.root, "groupwritable")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := try(FileWitnessOptions{Dir: open, ProtectedPaths: []string{f.protected}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("group-writable witness dir err = %v, want ErrWitnessInsecure", err)
	}
	unsafeParent := filepath.Join(f.root, "sharedparent")
	if err := os.Mkdir(unsafeParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeParent, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := try(FileWitnessOptions{Dir: filepath.Join(unsafeParent, "w"), ProtectedPaths: []string{f.protected}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("witness under world-writable non-sticky parent err = %v, want ErrWitnessInsecure", err)
	}
	link := filepath.Join(f.root, "link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Fatal(err)
	}
	if err := try(FileWitnessOptions{Dir: filepath.Join(link, "viasymlink"), ProtectedPaths: []string{f.protected}, AllowSameDevice: true}); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("witness through symlink err = %v, want ErrWitnessInsecure", err)
	}

	w := f.enroll(t)
	if ind := w.Independence(); ind.Qualified() || !ind.SameDeviceOverride || !ind.OwnerOnly {
		t.Fatalf("same-device override independence = %+v, must not qualify", ind)
	}
	if err := os.Chmod(f.logPath(), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("group-readable log err = %v, want ErrWitnessInsecure", err)
	}
	if err := os.Chmod(f.logPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(f.dir, fileWitnessLockName), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("world-writable lock file err = %v, want ErrWitnessInsecure", err)
	}
}

// TestFileWitnessSeparateDeviceQualifies runs only where a second filesystem
// is available (for example tmpfs at /dev/shm beside the test temp dir).
func TestFileWitnessSeparateDeviceQualifies(t *testing.T) {
	const shm = "/dev/shm"
	f := newFileWitnessFixture(t)
	shmDev, err1 := pathDevice(shm)
	tmpDev, err2 := pathDevice(f.protected)
	if err1 != nil || err2 != nil || shmDev == tmpDev {
		t.Skip("no second filesystem available for a separate-device witness")
	}
	parent, err := os.MkdirTemp(shm, "qmw")
	if err != nil {
		t.Skipf("cannot create a private dir on %s: %v", shm, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	w, err := InitFileWitness(FileWitnessOptions{Dir: filepath.Join(parent, "w"), ProtectedPaths: []string{f.protected}}, f.store.Snapshot(), f.now)
	if err != nil {
		t.Fatalf("InitFileWitness on separate device: %v", err)
	}
	if ind := w.Independence(); !ind.Qualified() || !ind.SeparateDevice || ind.SameDeviceOverride {
		t.Fatalf("separate-device independence = %+v, want qualified", ind)
	}
	// The opened inode must be on that mount too. A file-level mount from
	// the protected device cannot inherit its parent directory's qualification.
	fdata, err := os.CreateTemp(f.protected, "row")
	if err != nil {
		t.Fatal(err)
	}
	defer fdata.Close()
	fi, err := fdata.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkWitnessFileInfo(w.logPath, fi); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("foreign file device accepted: %v", err)
	}
}

func TestFileWitnessConcurrentHandlesSerializeAppends(t *testing.T) {
	f := newFileWitnessFixture(t)
	f.enroll(t)
	const handles, perHandle = 4, 8
	ws := make([]*FileWitness, handles)
	for i := range ws {
		w, err := OpenFileWitness(f.opts())
		if err != nil {
			t.Fatalf("OpenFileWitness %d: %v", i, err)
		}
		ws[i] = w
	}
	var wg sync.WaitGroup
	errs := make(chan error, handles)
	for i, w := range ws {
		wg.Add(1)
		go func(i int, w *FileWitness) {
			defer wg.Done()
			for done := 0; done < perHandle; {
				fr, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
				if err != nil {
					errs <- err
					return
				}
				snap := NewStateSnapshot(InstallationMeta{
					InstallationID: "inst-fw-0001", HistoryLineage: "lin-fw-0001", Epoch: 1, FenceTerm: 1,
					CommitPos: fr.FrontierPos + 1, Mode: AuthorityGradeAuthoritativeV2, MinVersion: ProtocolVersion, LastTimeHighWater: f.now.Add(time.Hour),
				})
				snap.Audit = append(snap.Audit, AuditEntry{Operation: fmt.Sprintf("h%d-%d", i, done)})
				redo, _ := MarshalSnapshotDeterministic(snap)
				_, err = w.AppendCommit(context.Background(), WitnessCommitRecord{
					InstallationID: "inst-fw-0001", HistoryLineage: "lin-fw-0001", Epoch: 1, FenceTerm: 1,
					CommitPos: fr.FrontierPos + 1, PrevStateRoot: fr.FrontierStateRoot, NewStateRoot: SHA256Digest(redo),
					CommittedAt: f.now.Add(time.Hour), Operation: "concurrent", RedoSnapshotJSON: redo,
				})
				switch {
				case err == nil:
					done++
				case errors.Is(err, ErrWitnessRejected):
					// Lost the race for this position; re-read and retry.
				default:
					errs <- err
					return
				}
			}
		}(i, w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent append: %v", err)
	}
	raw, err := os.ReadFile(f.logPath())
	if err != nil {
		t.Fatal(err)
	}
	st, err := parseFileWitnessLog(raw)
	if err != nil {
		t.Fatalf("log after concurrent appends: %v", err)
	}
	if st.latestPos() != handles*perHandle || len(st.entries) != handles*perHandle {
		t.Fatalf("frontier %d with %d entries, want %d contiguous", st.latestPos(), len(st.entries), handles*perHandle)
	}
}

func TestFileWitnessCompactionPreservesFrontier(t *testing.T) {
	f := newFileWitnessFixture(t)
	o := f.opts()
	o.CompactAboveBytes = 1
	o.RetainEntries = 2
	if _, err := InitFileWitness(o, f.store.Snapshot(), f.now); err != nil {
		t.Fatal(err)
	}
	w, err := OpenFileWitness(o)
	if err != nil {
		t.Fatal(err)
	}
	e := f.engine(t, w)
	f.closeTasks(t, e, "c", 2)
	restorable := f.store.Snapshot() // pos 2
	f.closeTasks(t, e, "d", 4)       // pos 6; checkpoint should sit at 4
	latest := f.store.Snapshot()

	fr, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
	if err != nil {
		t.Fatal(err)
	}
	if fr.FrontierPos != 6 || fr.FrontierStateRoot != ComputeStateRoot(latest) || fr.CheckpointPos != 4 || len(fr.RedoEntries) != 2 {
		t.Fatalf("compacted frontier pos %d checkpoint %d entries %d", fr.FrontierPos, fr.CheckpointPos, len(fr.RedoEntries))
	}
	if res := e.CheckContinuity(context.Background()); !res.Verified() {
		t.Fatalf("continuity after compaction = %+v", res)
	}
	// Storage restored to before the retained checkpoint fails closed.
	f.store.ReplaceStateForFaultInjection(restorable)
	if _, perr := e.VerifyRestoreContinuity(context.Background()); perr == nil {
		t.Fatal("restore older than the retained checkpoint was accepted")
	}
	if m := f.store.Snapshot().Meta; m.Barrier != BarrierStopped || m.ContinuityProved {
		t.Fatalf("meta = %+v, want STOPPED unproved", m)
	}
	// Explicit compaction keeps the frontier and the witness identity.
	if err := w.Compact(context.Background(), 1); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	w2, err := OpenFileWitness(o)
	if err != nil || w2.ID() != w.ID() {
		t.Fatalf("reopen after compaction: id %q vs %q, %v", w2.ID(), w.ID(), err)
	}
	fr2, err := w2.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
	if err != nil || fr2.FrontierPos != 6 || fr2.CheckpointPos != 5 || fr2.FenceTerm != fr.FenceTerm || !fr2.TimeHighWater.Equal(fr.TimeHighWater) {
		t.Fatalf("after explicit compaction: %+v, %v", fr2, err)
	}
}

// With a real clock, concurrent writers and continuity checks must never
// observe one another as a clock rollback or a gap: the clock is sampled under
// the storage owner's lock.
func TestFileWitnessConcurrentWritersAndChecksWithSystemClock(t *testing.T) {
	f := newFileWitnessFixture(t)
	f.store.ReplaceStateForFaultInjection(func() *StateSnapshot {
		s := f.store.Snapshot()
		s.Meta.LastTimeHighWater = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		return s
	}())
	w := f.enroll(t)
	e, err := NewEngine(EngineConfig{}, f.store, w, SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	const writers, perWriter = 3, 10
	var wg sync.WaitGroup
	errs := make(chan error, writers+1)
	stop := make(chan struct{})
	for i := range writers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range perWriter {
				if _, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: fmt.Sprintf("w%d-%d", i, j), Incarnation: 1, Operator: true}); perr != nil {
					errs <- fmt.Errorf("writer %d close %d: %v", i, j, perr)
					return
				}
			}
		}(i)
	}
	checkerDone := make(chan struct{})
	go func() {
		defer close(checkerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if res := e.CheckContinuity(context.Background()); !res.Verified() {
				errs <- fmt.Errorf("continuity during concurrent writes: %+v", res)
				return
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-checkerDone
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if m := f.store.Snapshot().Meta; m.CommitPos != writers*perWriter || m.Barrier != BarrierActive {
		t.Fatalf("after concurrent writers: %+v", m)
	}
}

func TestGateContinuityLatchesOnlyPositiveStorageMismatch(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	if perr := e.RecordWitnessEnrollment(context.Background(), w.ID(), "op"); perr != nil {
		t.Fatal(perr)
	}
	f.closeTasks(t, e, "g", 2)
	latest := f.store.Snapshot()

	if res, latched := e.GateContinuity(context.Background()); !res.Verified() || latched || res.EnrolledWitnessID != w.ID() || res.WitnessID != w.ID() {
		t.Fatalf("gate on healthy storage = %+v latched=%v", res, latched)
	}

	// A different witness for the same installation and lineage (for example
	// a re-created directory) is foreign: refused, never latched.
	other := filepath.Join(f.root, "witness2")
	o := f.opts()
	o.Dir = other
	w2, err := InitFileWitness(o, latest, f.now)
	if err != nil {
		t.Fatal(err)
	}
	e2 := f.engine(t, w2)
	res, latched := e2.GateContinuity(context.Background())
	if res.Status != ContinuityForeign || res.Reason != "witness_identity_mismatch" || latched {
		t.Fatalf("gate with unenrolled witness = %+v latched=%v", res, latched)
	}
	if m := f.store.Snapshot().Meta; m.Barrier != BarrierActive {
		t.Fatalf("foreign witness latched the barrier: %+v", m)
	}
	if _, perr := e2.VerifyRestoreContinuity(context.Background()); perr == nil {
		t.Fatal("VerifyRestoreContinuity accepted an unenrolled witness")
	}
	if m := f.store.Snapshot().Meta; m.Barrier != BarrierStopped || m.UncertaintyReason != "witness_identity_mismatch" {
		t.Fatalf("explicit verify with wrong witness: %+v", m)
	}

	// Behind with the enrolled witness: the gate latches atomically.
	g := newFileWitnessFixture(t)
	gw := g.enroll(t)
	ge := g.engine(t, gw)
	if perr := ge.RecordWitnessEnrollment(context.Background(), gw.ID(), "op"); perr != nil {
		t.Fatal(perr)
	}
	older := g.store.Snapshot()
	g.closeTasks(t, ge, "h", 1)
	g.store.ReplaceStateForFaultInjection(older)
	fresh := g.engine(t, gw)
	res, latched = fresh.GateContinuity(context.Background())
	if res.Status != ContinuityBehind || !latched {
		t.Fatalf("gate behind = %+v latched=%v", res, latched)
	}
	if m := g.store.Snapshot().Meta; m.Barrier != BarrierStopped || m.UncertaintyReason != "startup_continuity_behind" {
		t.Fatalf("latched meta = %+v", m)
	}
	if res, latched := fresh.GateContinuity(context.Background()); res.Status != ContinuityStopped || latched {
		t.Fatalf("second gate = %+v latched=%v, want stopped and not re-latched", res, latched)
	}
}

func TestDirectCloseRefusesAuthorityGovernedTask(t *testing.T) {
	f := newFileWitnessFixture(t)
	s := f.store.Snapshot()
	s.Beads["gov-1"] = &BeadRecord{BeadID: "gov-1", Kind: BeadKindTask, Incarnation: 1, Status: BeadStatusOpen}
	f.store.ReplaceStateForFaultInjection(s)
	e := f.engine(t, f.enroll(t))
	_, perr := e.CommitDirectClose(context.Background(), DirectCloseRequest{TaskID: "gov-1", Incarnation: 1, Operator: true})
	if perr == nil || perr.Code != CodeInvalidTransition || perr.Details["reason"] != "authority_governed_task" {
		t.Fatalf("direct close of governed task = %v", perr)
	}
	if m := f.store.Snapshot().Meta; m.CommitPos != 0 || m.Barrier != BarrierActive {
		t.Fatalf("meta after refusal = %+v", m)
	}
}

func TestEnrolledInstallationNeverSealsWithoutWitness(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	if perr := e.RecordWitnessEnrollment(context.Background(), w.ID(), "op"); perr != nil {
		t.Fatal(perr)
	}
	if err := e.EnterStoppedBarrier(context.Background(), UncertaintyHistoryUnproven, "test"); err != nil {
		t.Fatal(err)
	}
	if _, perr := e.VerifyRestoreContinuity(context.Background()); perr != nil {
		t.Fatalf("VerifyRestoreContinuity: %v", perr)
	}
	before := f.store.Snapshot().Meta
	other := f.opts()
	other.Dir = filepath.Join(f.root, "another")
	otherWitness, err := InitFileWitness(other, f.store.Snapshot(), f.now)
	if err != nil {
		t.Fatal(err)
	}
	memoryWitness, err := NewInMemoryWitness(f.store.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []Witness{nil, memoryWitness, otherWitness} {
		eng := f.engine(t, wrong)
		if perr := eng.ReleaseFromStopped(context.Background(), ReleaseRequest{NewFenceTerm: 5, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true}); perr == nil {
			t.Fatal("release accepted without the enrolled witness")
		}
	}
	if after := f.store.Snapshot().Meta; after.CommitPos != before.CommitPos || after.Barrier != BarrierStopped {
		t.Fatalf("meta after witnessless release = %+v", after)
	}
}

func TestFileWitnessRefusesSymlinkedFilesAndPreQualifiesBeforeCreate(t *testing.T) {
	f := newFileWitnessFixture(t)
	inside := filepath.Join(f.protected, "w")
	if _, err := InitFileWitness(FileWitnessOptions{Dir: inside, ProtectedPaths: []string{f.protected}, AllowSameDevice: true}, f.store.Snapshot(), f.now); !errors.Is(err, ErrWitnessNotIndependent) {
		t.Fatalf("init inside PGDATA err = %v", err)
	}
	if _, err := os.Lstat(inside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected witness dir was created inside PGDATA: %v", err)
	}
	w := f.enroll(t)
	elsewhere := filepath.Join(f.root, "elsewhere")
	if err := os.WriteFile(elsewhere, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(f.dir, fileWitnessLockName)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, lock); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001"); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("symlinked lock file err = %v, want ErrWitnessInsecure", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.logPath())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(f.root, "real-log")
	if err := os.WriteFile(real, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.logPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, f.logPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileWitness(f.opts()); !errors.Is(err, ErrWitnessInsecure) {
		t.Fatalf("symlinked log err = %v, want ErrWitnessInsecure", err)
	}
}

func TestFileWitnessCompactKeepNoneCheckpointsAtFrontier(t *testing.T) {
	f := newFileWitnessFixture(t)
	w := f.enroll(t)
	e := f.engine(t, w)
	f.closeTasks(t, e, "k", 3)
	if err := w.Compact(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	fr, err := w.ReadBarrier(context.Background(), "inst-fw-0001", "lin-fw-0001")
	if err != nil || fr.FrontierPos != 3 || fr.CheckpointPos != 3 || len(fr.RedoEntries) != 0 || fr.FrontierStateRoot != ComputeStateRoot(f.store.Snapshot()) {
		t.Fatalf("keep-none compaction = %+v, %v", fr, err)
	}
	f.closeTasks(t, e, "after", 1)
	if res := e.CheckContinuity(context.Background()); !res.Verified() || res.WitnessFrontierPos != 4 {
		t.Fatalf("after append past compacted checkpoint: %+v", res)
	}
}
