package grpcutil

import (
	"context"
	"net/netip"
	"strings"

	"google.golang.org/grpc/peer"
)

// MachineCallerAddr returns the address the call's connection came from, or
// the zero Addr when that address cannot stand for a machine. A connection
// over loopback is one: it reaches the server from any program on the server's
// own host and through every SSH tunnel to it. Request metadata is not read,
// because the caller writes it.
func MachineCallerAddr(ctx context.Context) netip.Addr {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return netip.Addr{}
	}
	addrPort, err := netip.ParseAddrPort(p.Addr.String())
	if err != nil {
		return netip.Addr{}
	}
	addr := addrPort.Addr().Unmap().WithZone("")
	if addr.IsLoopback() || addr.IsUnspecified() {
		return netip.Addr{}
	}
	return addr
}

// CalledFromMachine reports whether the call's connection came from the
// machine whose private network address is recorded. The address
// may be written as a prefix of that one address. An empty or malformed
// recorded address matches no caller.
func CalledFromMachine(ctx context.Context, recorded string) bool {
	caller := MachineCallerAddr(ctx)
	if !caller.IsValid() {
		return false
	}
	recorded = strings.TrimSpace(recorded)
	want, err := netip.ParseAddr(recorded)
	if prefix, prefixErr := netip.ParsePrefix(recorded); prefixErr == nil && prefix.IsSingleIP() {
		want, err = prefix.Addr(), nil
	}
	return err == nil && want.Unmap() == caller
}
