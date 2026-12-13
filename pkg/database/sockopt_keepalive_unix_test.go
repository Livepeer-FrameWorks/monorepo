//go:build linux || darwin

package database

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// readKeepAlive reads conn's keepalive settings, with idleOpt naming the
// platform's TCP idle-time option.
func readKeepAlive(t *testing.T, conn *net.TCPConn, idleOpt int) (enabled bool, idle, interval time.Duration, count int) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var on, idleS, intervalS int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		get := func(level, opt int) int {
			value, getErr := unix.GetsockoptInt(int(fd), level, opt)
			if getErr != nil && sockErr == nil {
				sockErr = getErr
			}
			return value
		}
		on = get(unix.SOL_SOCKET, unix.SO_KEEPALIVE)
		idleS = get(unix.IPPROTO_TCP, idleOpt)
		intervalS = get(unix.IPPROTO_TCP, unix.TCP_KEEPINTVL)
		count = get(unix.IPPROTO_TCP, unix.TCP_KEEPCNT)
	}); err != nil {
		t.Fatal(err)
	}
	if sockErr != nil {
		t.Fatal(sockErr)
	}
	return on != 0, time.Duration(idleS) * time.Second, time.Duration(intervalS) * time.Second, count
}
