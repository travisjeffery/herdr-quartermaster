//go:build linux

package waitauthority

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// PeerCred holds kernel-verified Unix domain socket peer credentials obtained
// via SO_PEERCRED. Callers cannot forge these values in request payloads.
type PeerCred struct {
	PID int32
	UID uint32
	GID uint32
}

// ReadUnixPeerCred reads kernel SO_PEERCRED from an accepted Unix domain socket.
func ReadUnixPeerCred(conn *net.UnixConn) (PeerCred, error) {
	if conn == nil {
		return PeerCred{}, errors.New("nil unix connection")
	}
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return PeerCred{}, fmt.Errorf("syscall conn: %w", err)
	}
	var (
		ucred   *unix.Ucred
		sockErr error
	)
	if err := rawConn.Control(func(fd uintptr) {
		ucred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return PeerCred{}, fmt.Errorf("control fd: %w", err)
	}
	if sockErr != nil {
		return PeerCred{}, fmt.Errorf("getsockopt SO_PEERCRED: %w", sockErr)
	}
	if ucred == nil {
		return PeerCred{}, errors.New("empty SO_PEERCRED result")
	}
	return PeerCred{
		PID: ucred.Pid,
		UID: ucred.Uid,
		GID: ucred.Gid,
	}, nil
}

// VerifySocketMode checks that path exists, is a Unix domain socket, and has
// exact permission bits matching expectedMode (e.g., 0600).
func VerifySocketMode(path string, expectedMode fs.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stat socket %q: %w", path, err)
	}
	if info.Mode()&fs.ModeSocket == 0 {
		return fmt.Errorf("path %q is not a unix socket", path)
	}
	if info.Mode().Perm() != expectedMode {
		return fmt.Errorf("socket %q mode %04o != required %04o", path, info.Mode().Perm(), expectedMode)
	}
	return nil
}
