//go:build linux

package storage

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestSentinelDialerLimitsUnacknowledgedData(t *testing.T) {
	l, err := net.Listen("tcp", testPublic+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conn, err := sentinelDialer(nil)(context.Background(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		got, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout)
	}); err != nil {
		t.Fatal(err)
	}
	if sockErr != nil {
		t.Fatal(sockErr)
	}
	if want := int(deadPeerTimeout / time.Millisecond); got != want {
		t.Errorf("TCP_USER_TIMEOUT = %d ms, want %d", got, want)
	}
}
