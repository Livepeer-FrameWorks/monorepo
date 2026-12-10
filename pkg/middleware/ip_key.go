package middleware

import (
	"net"
	"net/netip"
)

// IPRateLimitKey returns the identity a per-client throttle counts an address
// under. An IPv4 address is its own key. An IPv6 address keys on its /64: a
// single subscriber line or host is routinely delegated a whole /64 and may
// send from any address in it, so a per-address bucket would give one caller
// 2^64 independent buckets. An unparsable value is returned unchanged.
func IPRateLimitKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// IPAuditPrefix returns the coarse network an address is recorded under in
// abuse telemetry: its IPv4 /24 or IPv6 /48, the same granularity Commodore
// stores for sign-in audits, so no full client address is retained. An
// unparsable value yields "".
func IPAuditPrefix(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ""
	}
	bits, prefix := 128, 48
	if v4 := parsed.To4(); v4 != nil {
		parsed, bits, prefix = v4, 32, 24
	}
	mask := net.CIDRMask(prefix, bits)
	return (&net.IPNet{IP: parsed.Mask(mask), Mask: mask}).String()
}
