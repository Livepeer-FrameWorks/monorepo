package noderelay

import (
	"net"
	"net/netip"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

// refusedIPv6 is all IPv6 space except global unicast, unique local and NAT64
// addresses, for which restream's policy decides. Any other space may be in
// use inside a network. IETF protocol assignments, which include Teredo, are
// global unicast but no node's address.
var refusedIPv6 = func() []*net.IPNet {
	decided := []netip.Prefix{
		netip.MustParsePrefix("2000::/3"), netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("64:ff9b::/96"),
	}
	refused := append(outside(netip.MustParsePrefix("::/0"), decided), netip.MustParsePrefix("2001::/23"))
	networks := make([]*net.IPNet, 0, len(refused))
	for _, prefix := range refused {
		networks = append(networks, &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), 128)})
	}
	return networks
}()

// outside returns the parts of prefix that are in none of the kept prefixes.
func outside(prefix netip.Prefix, kept []netip.Prefix) []netip.Prefix {
	overlaps := false
	for _, keep := range kept {
		if keep.Overlaps(prefix) {
			if keep.Bits() <= prefix.Bits() {
				return nil
			}
			overlaps = true
		}
	}
	if !overlaps {
		return []netip.Prefix{prefix}
	}
	bits := prefix.Bits()
	upper := prefix.Addr().As16()
	upper[bits/8] |= 1 << (7 - bits%8)
	return append(outside(netip.PrefixFrom(prefix.Addr(), bits+1), kept),
		outside(netip.PrefixFrom(netip.AddrFrom16(upper), bits+1), kept)...)
}

func publicPolicy() restream.DestinationPolicy {
	return restream.DestinationPolicy{DeniedCIDRs: refusedIPv6}
}

// privatePolicy also allows RFC 1918, unique local and shared addresses, the
// last of which mesh networks use. restream still refuses cloud metadata
// addresses within those ranges, and loopback and link-local addresses.
func privatePolicy() restream.DestinationPolicy {
	policy := publicPolicy()
	policy.AllowPrivate = true
	policy.AllowedCIDRs = []*net.IPNet{{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}}
	return policy
}

// addressAllowed refuses zones, as they name an interface of the host that
// resolved the address.
func addressAllowed(policy restream.DestinationPolicy, address netip.Addr) bool {
	return address.IsValid() && address.Zone() == "" && policy.ValidateIP(address.Unmap().AsSlice()) == nil
}
