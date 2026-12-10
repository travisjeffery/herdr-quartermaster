package legacy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Compile-time check that *Store implements store.Store.
var _ store.Store = (*Store)(nil)

// BDRunner executes the legacy bd CLI with the given environment and arguments.
// Tests and custom callers may inject a stub runner via Config.BDRunner.
type BDRunner func(ctx context.Context, env []string, args ...string) (stdout, stderr []byte, err error)

// Config configures a legacy Dolt + state-dir Store instance.
type Config struct {
	// StateDir is the root Quartermaster state directory (e.g. ~/.local/state/quartermaster).
	StateDir string
	// BeadsDir pins BEADS_DIR for legacy bd CLI invocations and scopes beads-cache invalidation.
	BeadsDir string
	// Actor sets BEADS_ACTOR for legacy bd CLI write commands when non-empty.
	Actor string
	// ReadOnly enables --readonly on bd reads and rejects store write operations with store.ErrReadOnly.
	ReadOnly bool
	// BDBinary overrides the legacy bd executable name/path (defaults to "bd").
	BDBinary string
	// BDRunner overrides subprocess execution for tests or embedded adapters.
	BDRunner BDRunner
	// Authority supplies the waitauthority.StorageBackend (e.g. DoltAuthorityStore or MemoryStore).
	Authority waitauthority.StorageBackend
	// EventMaxFileBytes sets the active event log rotation threshold (defaults to 4 MiB).
	EventMaxFileBytes int64
	// EventMaxArchives sets the maximum retained rotated event segments (0 uses default 4; negative disables archive retention).
	EventMaxArchives int
	// EventWaitPollInterval sets the cross-process wait poll interval (defaults to 15ms).
	EventWaitPollInterval time.Duration
	// Now overrides the wall clock for deterministic testing (defaults to time.Now).
	Now func() time.Time
}

// Store is the thin legacy store.Store adapter over existing Dolt/bd and
// state-dir JSON/JSONL persistence with zero behavioral change.
type Store struct {
	cfg       Config
	tasks     *TaskStore
	events    *EventStore
	runs      *RunStore
	reviews   *ReviewStore
	verify    *VerifyStore
	distill   *DistillStore
	friction  *FrictionStore
	ops       *OpsStore
	authority waitauthority.StorageBackend
}

// Open constructs a legacy Store rooted at cfg.StateDir (and optional cfg.BeadsDir).
// Open performs no filesystem mutations so read-only callers stay inert on empty directories.
func Open(cfg Config) (*Store, error) {
	cfg.StateDir = strings.TrimSpace(cfg.StateDir)
	if cfg.StateDir == "" {
		return nil, fmt.Errorf("%w: legacy store requires StateDir", store.ErrInvalidInput)
	}
	cfg.StateDir = filepath.Clean(cfg.StateDir)
	cfg.BeadsDir = strings.TrimSpace(cfg.BeadsDir)
	if cfg.BeadsDir != "" {
		cfg.BeadsDir = filepath.Clean(cfg.BeadsDir)
	}
	if strings.TrimSpace(cfg.BDBinary) == "" {
		cfg.BDBinary = "bd"
	}
	if cfg.EventMaxFileBytes <= 0 {
		cfg.EventMaxFileBytes = 4 << 20
	}
	if cfg.EventMaxArchives < 0 {
		cfg.EventMaxArchives = 0
	} else if cfg.EventMaxArchives == 0 {
		cfg.EventMaxArchives = 4
	}
	if cfg.EventWaitPollInterval <= 0 {
		cfg.EventWaitPollInterval = 15 * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	s := &Store{
		cfg:       cfg,
		authority: cfg.Authority,
	}
	s.tasks = &TaskStore{s: s}
	s.events = &EventStore{s: s}
	s.runs = &RunStore{s: s}
	s.reviews = &ReviewStore{s: s}
	s.verify = &VerifyStore{s: s}
	s.distill = &DistillStore{s: s}
	s.friction = &FrictionStore{s: s}
	s.ops = &OpsStore{s: s}
	return s, nil
}

func (s *Store) Tasks() store.TaskStore                  { return s.tasks }
func (s *Store) Events() store.EventStore                { return s.events }
func (s *Store) Runs() store.RunStore                    { return s.runs }
func (s *Store) Reviews() store.ReviewStore              { return s.reviews }
func (s *Store) Verify() store.VerifyStore               { return s.verify }
func (s *Store) Distill() store.DistillStore             { return s.distill }
func (s *Store) Friction() store.FrictionStore           { return s.friction }
func (s *Store) Ops() store.OpsStore                     { return s.ops }
func (s *Store) Authority() waitauthority.StorageBackend { return s.authority }
func (s *Store) Close() error                            { return nil }
func (s *Store) StateDir() string                        { return s.cfg.StateDir }
func (s *Store) BeadsDir() string                        { return s.cfg.BeadsDir }
func (s *Store) now() time.Time                          { return s.cfg.Now().UTC() }
func (s *Store) runDir() string                          { return filepath.Join(s.cfg.StateDir, "run") }
func (s *Store) checkWritable() error {
	if s.cfg.ReadOnly {
		return store.ErrReadOnly
	}
	return nil
}

// HealthCheck verifies that StateDir (when present) and optional BeadsDir (when
// present) are valid accessible directories without creating or mutating files.
func (s *Store) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fi, err := os.Stat(s.cfg.StateDir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%w: state dir %s is not a directory", store.ErrUnavailable, s.cfg.StateDir)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: stat state dir %s: %v", store.ErrUnavailable, s.cfg.StateDir, err)
	}
	if s.cfg.BeadsDir != "" {
		if fi, err := os.Stat(s.cfg.BeadsDir); err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("%w: beads dir %s is not a directory", store.ErrUnavailable, s.cfg.BeadsDir)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: stat beads dir %s: %v", store.ErrUnavailable, s.cfg.BeadsDir, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Shared filesystem, locking, and path hygiene helpers matching root conventions

var processLocks sync.Map // clean lock path -> *sync.Mutex

func lockMutexFor(path string) *sync.Mutex {
	m, _ := processLocks.LoadOrStore(filepath.Clean(path), &sync.Mutex{})
	return m.(*sync.Mutex)
}

func withFlock(dir, lockPath string, fn func() error) error {
	mu := lockMutexFor(lockPath)
	mu.Lock()
	defer mu.Unlock()
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lf.Chmod(0o600); err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", filepath.Base(lockPath), err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func withFlockNB(dir, lockPath, busyMsg string, fn func() error) error {
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("%w: %s", store.ErrBusy, busyMsg)
		}
		return err
	}
	defer func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}()
	return fn()
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func writeAtomicMode(path string, data []byte, dirPerm, filePerm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	if dirPerm == 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(filePerm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	syncDir(dir)
	return nil
}

func writeAtomicPrivate(path string, data []byte) error {
	return writeAtomicMode(path, data, 0o700, 0o600)
}

func writeAtomic(path string, data []byte) error {
	return writeAtomicMode(path, data, 0o755, 0o644)
}

func appendPrivateJSONL(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	line := append(b, '\n')
	if fi, serr := f.Stat(); serr == nil && fi.Size() > 0 {
		var last [1]byte
		if _, rerr := f.ReadAt(last[:], fi.Size()-1); rerr == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, err = f.Write(line)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func agentName(taskID string) string {
	return strings.ReplaceAll(strings.ToLower(taskID), ".", "-")
}

func safePathSegment(seg string) error {
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "/\\\x00") {
		return fmt.Errorf("%w: unsafe path segment %q", store.ErrInvalidInput, seg)
	}
	return nil
}

func mintHexTag(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}
