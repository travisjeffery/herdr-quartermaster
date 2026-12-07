//go:build !linux

package waitauthority

import (
	"errors"
	"io/fs"
	"net"
)

// PeerCred holds kernel-verified Unix domain socket peer credentials.
type PeerCred struct {
	PID int32
	UID uint32
	GID uint32
}

// ErrPeerCredUnsupported is returned on platforms without Linux SO_PEERCRED.
var ErrPeerCredUnsupported = errors.New("SO_PEERCRED unsupported on this platform")

// ReadUnixPeerCred returns ErrPeerCredUnsupported on non-Linux platforms.
func ReadUnixPeerCred(_ *net.UnixConn) (PeerCred, error) {
	return PeerCred{}, ErrPeerCredUnsupported
}

// VerifySocketMode returns ErrPeerCredUnsupported on non-Linux platforms.
func VerifySocketMode(_ string, _ fs.FileMode) error {
	return ErrPeerCredUnsupported
}
