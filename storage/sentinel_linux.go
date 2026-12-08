//go:build linux

package storage

import (
	"syscall"
	"time"
)

// tcpUserTimeout is TCP_USER_TIMEOUT from linux/tcp.h; the syscall package
// does not define it.
const tcpUserTimeout = 0x12

func init() {
	dialControl = limitUnacknowledged
}

// limitUnacknowledged makes the kernel drop a connection whose data has gone
// unacknowledged for deadPeerTimeout, instead of resending it for about 15
// minutes (net.ipv4.tcp_retries2), and lets keep-alive give up on the same
// limit.
func limitUnacknowledged(_, _ string, c syscall.RawConn) error {
	var sockErr error
	err := c.Control(func(fd uintptr) {
		sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(deadPeerTimeout/time.Millisecond))
	})
	if err != nil {
		return err
	}
	return sockErr
}
