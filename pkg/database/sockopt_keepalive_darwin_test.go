package database

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// socketKeepAlive reads conn's keepalive settings from the kernel.
func socketKeepAlive(t *testing.T, conn *net.TCPConn) (enabled bool, idle, interval time.Duration, count int) {
	t.Helper()
	return readKeepAlive(t, conn, unix.TCP_KEEPALIVE)
}
