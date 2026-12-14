//go:build !linux

package main

import "net"

func unixConnPeerCred(net.Conn) (int, uint32, bool) {
	return 0, 0, false
}
