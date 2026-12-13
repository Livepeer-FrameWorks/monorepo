//go:build !linux && !darwin

package database

import (
	"net"
	"testing"
	"time"
)

// socketKeepAlive skips where the test does not know how to read the
// platform's keepalive settings.
func socketKeepAlive(t *testing.T, _ *net.TCPConn) (enabled bool, idle, interval time.Duration, count int) {
	t.Skip("reading TCP keepalive settings is implemented for linux and darwin")
	return false, 0, 0, 0
}
