package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// handoffDialTimeout bounds the wait for a predecessor's handoff socket.
const handoffDialTimeout = 2 * time.Second

// ListenShared returns the public listener for addr.
//
// It first asks a running predecessor, through the Unix socket at
// handoffPath, for its listening socket. Both processes then accept from
// one socket and one queue, so when the predecessor stops accepting during
// a deploy no queued connection is lost. With SO_REUSEPORT alone each
// process would own a separate queue, and the kernel resets connections
// still queued on a socket when it closes.
//
// Without a reachable predecessor (first start, or it crashed) it binds
// addr itself, with SO_REUSEPORT so a predecessor that cannot hand off
// does not block the bind. An empty handoffPath skips the handoff.
func ListenShared(addr, handoffPath string) (net.Listener, error) {
	if handoffPath != "" {
		listener, err := receiveListener(handoffPath)
		switch {
		case err == nil && sameAddr(listener.Addr(), addr):
			log.Printf("server: took over listening socket %s from predecessor", listener.Addr())
			return listener, nil
		case err == nil:
			log.Printf("server: predecessor listens on %s, not %s; binding a new socket", listener.Addr(), addr)
			_ = listener.Close()
		case !errors.Is(err, errNoPredecessor):
			log.Printf("server: listener handoff failed, binding a new socket: %v", err)
		}
	}
	config := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var sockErr error
		if err := conn.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}); err != nil {
			return err
		}
		return sockErr
	}}
	return config.Listen(context.Background(), "tcp", addr)
}

var errNoPredecessor = errors.New("server: no predecessor at handoff socket")

func sameAddr(got net.Addr, want string) bool {
	wantAddr, err := net.ResolveTCPAddr("tcp", want)
	if err != nil {
		return false
	}
	gotAddr, ok := got.(*net.TCPAddr)
	if !ok || gotAddr.Port != wantAddr.Port {
		return false
	}
	// Go binds an empty or unspecified host ("", 0.0.0.0, ::) to the
	// dual-stack wildcard, which reports itself as [::].
	if wantAddr.IP == nil || wantAddr.IP.IsUnspecified() {
		return gotAddr.IP == nil || gotAddr.IP.IsUnspecified()
	}
	return gotAddr.IP.Equal(wantAddr.IP)
}

func receiveListener(path string) (net.Listener, error) {
	conn, err := net.DialTimeout("unix", path, handoffDialTimeout)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, errNoPredecessor
		}
		return nil, err
	}
	defer conn.Close()
	unixConn := conn.(*net.UnixConn)
	if err := unixConn.SetDeadline(time.Now().Add(handoffDialTimeout)); err != nil {
		return nil, err
	}
	buf := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, _, _, err := unixConn.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, fmt.Errorf("read handoff: %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(messages) != 1 {
		return nil, fmt.Errorf("parse handoff: %d messages, %v", len(messages), err)
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 1 {
		return nil, fmt.Errorf("parse handoff rights: %d fds, %v", len(fds), err)
	}
	file := os.NewFile(uintptr(fds[0]), "handoff-listener")
	defer file.Close()
	// FileListener duplicates the descriptor; both processes now share one
	// open socket.
	return net.FileListener(file)
}

// ServeHandoff hands listener's socket to each successor that connects to
// the Unix socket at path, until the returned stop function is called. Only
// processes of the same user are served. stop removes path only while it
// is still this process's socket: once a successor has bound its own there,
// it is left alone. If that successor dies, its stale file is replaced by
// nothing, and the next deploy falls back to binding a fresh socket.
func ServeHandoff(listener net.Listener, path string) (stop func(), err error) {
	rawListener, ok := listener.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("server: listener %T cannot be handed off", listener)
	}
	raw, err := rawListener.SyscallConn()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("server: handoff dir: %w", err)
	}
	// The predecessor's socket file, if any, is replaced: it has already
	// handed its listener to this process.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("server: remove stale handoff socket: %w", err)
	}
	handoff, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("server: handoff socket: %w", err)
	}
	handoff.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		_ = handoff.Close()
		return nil, fmt.Errorf("server: handoff socket permissions: %w", err)
	}
	own, err := os.Stat(path)
	if err != nil {
		_ = handoff.Close()
		return nil, fmt.Errorf("server: handoff socket: %w", err)
	}
	go func() {
		for {
			conn, err := handoff.AcceptUnix()
			if err != nil {
				return
			}
			if err := sendListener(conn, raw); err != nil {
				log.Printf("server: listener handoff: %v", err)
			}
			_ = conn.Close()
		}
	}()
	return func() {
		_ = handoff.Close()
		if current, err := os.Stat(path); err == nil && os.SameFile(own, current) {
			_ = os.Remove(path)
		}
	}, nil
}

func sendListener(conn *net.UnixConn, listener syscall.RawConn) error {
	if err := checkPeerUID(conn); err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(handoffDialTimeout)); err != nil {
		return err
	}
	// Send the descriptor from inside Control rather than through File(),
	// which would duplicate it in blocking mode shared with this listener.
	var sendErr error
	if err := listener.Control(func(fd uintptr) {
		_, _, sendErr = conn.WriteMsgUnix([]byte{0}, unix.UnixRights(int(fd)), nil)
	}); err != nil {
		return err
	}
	return sendErr
}
