//go:build !linux

package database

import "syscall"

// controlClientSocket leaves the socket unchanged where TCP_USER_TIMEOUT does
// not exist. Services run on Linux; other platforms only build for
// development.
func controlClientSocket(_, _ string, _ syscall.RawConn) error {
	return nil
}
