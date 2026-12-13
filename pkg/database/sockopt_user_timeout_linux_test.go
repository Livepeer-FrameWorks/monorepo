package database

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// socketUserTimeout reads conn's TCP_USER_TIMEOUT from the kernel.
func socketUserTimeout(t *testing.T, conn *net.TCPConn) (time.Duration, bool) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var ms int
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		ms, sockErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}); err != nil {
		t.Fatal(err)
	}
	if sockErr != nil {
		t.Fatal(sockErr)
	}
	return time.Duration(ms) * time.Millisecond, true
}
