//go:build unix

package waitauthority

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func statT(fi fs.FileInfo) (*syscall.Stat_t, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, errors.New("platform stat unavailable")
	}
	return st, nil
}

func pathDevice(path string) (uint64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat %s: %w", path, err)
	}
	st, err := statT(fi)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %v", ErrWitnessNotIndependent, path, err)
	}
	return uint64(st.Dev), nil // Dev is int32 on darwin.
}

func checkOwnedByUs(path string, fi fs.FileInfo) error {
	st, err := statT(fi)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrWitnessInsecure, path, err)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%w: %s is owned by uid %d, not %d", ErrWitnessInsecure, path, st.Uid, os.Geteuid())
	}
	if fi.Mode().IsRegular() {
		// A separate mount for the directory does not qualify a file bind-
		// mounted from another device. Check the opened inode, not its name.
		dev, err := pathDevice(filepath.Dir(path))
		if err != nil {
			return err
		}
		if uint64(st.Dev) != dev {
			return fmt.Errorf("%w: witness file is not on its directory device", ErrWitnessNotIndependent)
		}
		if st.Nlink != 1 {
			return fmt.Errorf("%w: witness file must have exactly one directory entry", ErrWitnessInsecure)
		}
	}
	return nil
}

func checkTrustedAncestor(path string, fi fs.FileInfo) error {
	st, err := statT(fi)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrWitnessInsecure, path, err)
	}
	if uid := int(st.Uid); uid != os.Geteuid() && uid != 0 {
		return fmt.Errorf("%w: ancestor %s is owned by uid %d", ErrWitnessInsecure, path, uid)
	}
	if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("%w: ancestor %s has mode %04o and is not sticky", ErrWitnessInsecure, path, fi.Mode().Perm())
	}
	return nil
}

// lockFile takes an flock on the witness lock file (exclusive for writers,
// shared for readers), polling so ctx cancellation is honored. The lock file
// is separate from the log so compaction's rename never drops the lock.
//
// Lock order: callers sealing against PostgreSQL acquire the database
// installation advisory lock and row locks first, then take this witness flock
// and hold it across COMMIT. Never acquire the witness flock before taking the
// PostgreSQL installation lock.
func (w *FileWitness) lockFile(ctx context.Context, exclusive bool) (func(), error) {
	ctx, cancel := witnessLockContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openNoFollow(w.lockPath, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrWitnessMissing
	}
	if err != nil {
		return nil, fmt.Errorf("%w: open witness lock: %v", ErrWitnessInsecure, err)
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%w: %s is not a regular file", ErrWitnessInsecure, w.lockPath)
	}
	if err == nil && fi.Mode().Perm()&0o077 != 0 {
		err = fmt.Errorf("%w: %s has mode %04o (want owner-only)", ErrWitnessInsecure, w.lockPath, fi.Mode().Perm())
	}
	if err == nil {
		err = checkOwnedByUs(w.lockPath, fi)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock witness: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("lock witness: %w", ctx.Err())
		case <-time.After(2 * time.Millisecond):
		}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// openNoFollow opens path without following a final symlink and without
// blocking on a FIFO or device planted in its place (O_NONBLOCK has no effect
// on the regular files the callers then require).
func openNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
}
