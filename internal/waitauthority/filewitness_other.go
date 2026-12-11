//go:build !unix

package waitauthority

import (
	"context"
	"fmt"
	"io/fs"
	"os"
)

// The durable file witness relies on POSIX ownership, device ids, and flock;
// on other platforms every qualification step fails closed.

func pathDevice(path string) (uint64, error) {
	return 0, fmt.Errorf("%w: device identity unsupported on this platform (%s)", ErrWitnessNotIndependent, path)
}

func checkOwnedByUs(path string, _ fs.FileInfo) error {
	return fmt.Errorf("%w: ownership checks unsupported on this platform (%s)", ErrWitnessInsecure, path)
}

func checkTrustedAncestor(path string, _ fs.FileInfo) error {
	return fmt.Errorf("%w: ownership checks unsupported on this platform (%s)", ErrWitnessInsecure, path)
}

func (w *FileWitness) lockFile(context.Context, bool) (func(), error) {
	return nil, fmt.Errorf("%w: file locking unsupported on this platform", ErrWitnessInsecure)
}

func openNoFollow(path string, _ int, _ os.FileMode) (*os.File, error) {
	return nil, fmt.Errorf("%w: no-follow open unsupported on this platform (%s)", ErrWitnessInsecure, path)
}
