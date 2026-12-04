//go:build linux

package main

import "golang.org/x/sys/unix"

// hideProcessFromAccount makes Helmsman not dumpable. MistServer runs under
// the same account; a dumpable Helmsman would let any MistServer process read
// its environment and memory and enter its mount namespace through
// /proc/<pid>/{environ,mem,fd,root}, around the MistServer unit's sandbox.
// Its /proc entries then belong to root, and ptrace and process_vm_readv by
// the account are refused.
func hideProcessFromAccount() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
