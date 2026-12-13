package database

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// clientUserTimeout is how long data this side wrote may stay unacknowledged
// before the kernel drops the connection. It matches the server's
// tcp_user_timeout (serverSocketParams).
const clientUserTimeout = 30 * time.Second

// controlClientSocket sets TCP_USER_TIMEOUT on a client socket before it
// connects. Keepalive probes only an idle socket; once a statement is written
// and the server stops answering, the kernel retransmits for about fifteen
// minutes before it fails the read. With this option the kernel drops the
// connection when written data stays unacknowledged for clientUserTimeout.
func controlClientSocket(_, _ string, c syscall.RawConn) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(clientUserTimeout.Milliseconds()))
	}); err != nil {
		return err
	}
	return sockErr
}
