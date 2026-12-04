//go:build !linux

package main

// hideProcessFromAccount has no equivalent outside Linux.
func hideProcessFromAccount() error { return nil }
