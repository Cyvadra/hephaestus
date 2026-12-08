//go:build !linux

package server

import "net"

// checkPeerUID is a no-op where SO_PEERCRED is unavailable. The handoff
// socket is mode 0600 in a 0700 directory, which already limits it to the
// owning user.
func checkPeerUID(*net.UnixConn) error { return nil }
