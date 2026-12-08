package server

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

// TestListenerHandoffKeepsQueuedConnections checks that a successor shares
// the predecessor's socket: connections queued before the predecessor
// closes its listener are accepted by the successor instead of reset.
func TestListenerHandoffKeepsQueuedConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.sock")
	old, err := ListenShared("127.0.0.1:0", path)
	if err != nil {
		t.Fatalf("predecessor listen: %v", err)
	}
	stopHandoff, err := ServeHandoff(old, path)
	if err != nil {
		t.Fatalf("ServeHandoff: %v", err)
	}
	addr := old.Addr().String()

	successor, err := ListenShared(addr, path)
	if err != nil {
		t.Fatalf("successor listen: %v", err)
	}
	defer successor.Close()
	if successor.Addr().String() != addr {
		t.Fatalf("successor addr = %s, want %s", successor.Addr(), addr)
	}

	// Queue connections nobody has accepted yet, then retire the
	// predecessor as a drain does.
	var clients []net.Conn
	for range 3 {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		clients = append(clients, conn)
	}
	stopHandoff()
	if err := old.Close(); err != nil {
		t.Fatalf("close predecessor: %v", err)
	}

	for index, client := range clients {
		if err := successor.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("deadline: %v", err)
		}
		server, err := successor.Accept()
		if err != nil {
			t.Fatalf("accept queued connection %d: %v", index, err)
		}
		if _, err := client.Write([]byte("x")); err != nil {
			t.Fatalf("write on queued connection %d: %v", index, err)
		}
		buf := make([]byte, 1)
		_ = server.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := server.Read(buf); err != nil {
			t.Fatalf("read on queued connection %d: %v", index, err)
		}
		server.Close()
	}
}

func TestListenSharedWithoutPredecessorBinds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sock")
	listener, err := ListenShared("127.0.0.1:0", path)
	if err != nil {
		t.Fatalf("ListenShared: %v", err)
	}
	listener.Close()
}

// TestSameAddrWildcard checks that wildcard listen addresses match the
// dual-stack socket Go binds for them, so the handoff is not skipped.
func TestSameAddrWildcard(t *testing.T) {
	cases := []struct {
		want  string
		got   *net.TCPAddr
		match bool
	}{
		{":9016", &net.TCPAddr{IP: net.IPv6unspecified, Port: 9016}, true},
		{"0.0.0.0:9016", &net.TCPAddr{IP: net.IPv6unspecified, Port: 9016}, true},
		{"[::]:9016", &net.TCPAddr{IP: net.IPv4zero, Port: 9016}, true},
		{":9016", &net.TCPAddr{IP: net.IPv6unspecified, Port: 9017}, false},
		{":9016", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9016}, false},
		{"127.0.0.1:9016", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9016}, true},
		{"127.0.0.1:9016", &net.TCPAddr{IP: net.IPv6unspecified, Port: 9016}, false},
	}
	for _, tc := range cases {
		if got := sameAddr(tc.got, tc.want); got != tc.match {
			t.Errorf("sameAddr(%s, %q) = %v, want %v", tc.got, tc.want, got, tc.match)
		}
	}
}
