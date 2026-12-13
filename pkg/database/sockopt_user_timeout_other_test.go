//go:build !linux

package database

import (
	"net"
	"testing"
	"time"
)

// socketUserTimeout reports no reading where TCP_USER_TIMEOUT does not exist.
func socketUserTimeout(_ *testing.T, _ *net.TCPConn) (time.Duration, bool) {
	return 0, false
}
