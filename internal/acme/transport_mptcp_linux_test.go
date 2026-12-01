//go:build linux

package acme

import (
	"context"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// tcpMPTCP is linux/tcp.h TCP_MPTCP (42); x/sys does not export it.
// getsockopt(TCP_MPTCP) returns the number of MPTCP subflows, so 0 means
// plain TCP. EPERM (what Go yields after SetMultipathTCP(false)),
// ENOPROTOOPT and EOPNOTSUPP (no MPTCP in the kernel) also mean not MPTCP.
const tcpMPTCP = 42

// PLAN §61 behavioural check: a connection from the CA dialer is plain TCP.
func TestCADialerConnectionIsPlainTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	conn, err := caDialer().DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var soErr error
	if err := raw.Control(func(fd uintptr) {
		v, soErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, tcpMPTCP)
	}); err != nil {
		t.Fatal(err)
	}
	switch soErr {
	case nil:
		if v != 0 {
			t.Fatalf("CA connection is MPTCP (TCP_MPTCP=%d)", v)
		}
	case unix.EPERM, unix.ENOPROTOOPT, unix.EOPNOTSUPP:
	default:
		t.Fatalf("TCP_MPTCP getsockopt: %v", soErr)
	}
}
