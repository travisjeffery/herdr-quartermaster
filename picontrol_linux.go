package main

import (
	"net"
	"syscall"
)

// unixConnPeerCred returns the Linux kernel-verified peer PID and UID of the
// process listening on a connected Unix domain socket (SO_PEERCRED).
func unixConnPeerCred(conn net.Conn) (pid int, uid uint32, ok bool) {
	uc, isUnix := conn.(*net.UnixConn)
	if !isUnix {
		return 0, 0, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, false
	}
	var cred *syscall.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || sockErr != nil || cred == nil {
		return 0, 0, false
	}
	return int(cred.Pid), cred.Uid, true
}
