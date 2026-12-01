package noderelay

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
)

func TestAddressPolicies(t *testing.T) {
	cases := []struct {
		kind            string
		public, private bool
		addresses       []string
	}{
		{"public", true, true, []string{
			"1.1.1.1", "93.184.216.34", "2606:4700::1111",
			"::ffff:1.1.1.1", "64:ff9b::101:101", "2002:101:101::1",
		}},
		{"private", false, true, []string{
			"10.0.0.1", "172.16.0.1", "192.168.1.1", "fd00::1",
			"::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::1",
		}},
		{"shared address space", false, true, []string{
			"100.64.0.1", "100.127.255.254", "::ffff:100.64.0.1", "64:ff9b::6440:1", "2002:6440:1::1",
		}},
		{"this host", false, false, []string{
			"127.0.0.1", "127.8.9.10", "::1", "0.0.0.0", "0.1.2.3", "::",
			"::ffff:127.0.0.1", "::127.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::1",
		}},
		{"link-local", false, false, []string{
			"169.254.1.1", "fe80::1", "::ffff:169.254.1.1", "64:ff9b::a9fe:101", "2002:a9fe:101::1",
		}},
		{"metadata", false, false, []string{
			"169.254.169.254", "169.254.170.2", "100.100.100.200", "fd00:ec2::254",
			"::ffff:100.100.100.200", "64:ff9b::6464:64c8", "2002:6464:64c8::1", "64:ff9b::a9fe:a9fe",
		}},
		{"multicast", false, false, []string{"224.0.0.1", "239.1.2.3", "ff02::1", "64:ff9b::e000:1"}},
		{"reserved", false, false, []string{
			"192.0.0.1", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "240.0.0.1", "255.255.255.255",
			"64:ff9b:1::a00:1", "fec0::1", "2001::1", "2001:2::1", "2001:10::1", "2001:db8::1", "3fff::1", "100::1",
		}},
		// None of these is global unicast space, so a network may use them for its own hosts.
		{"IPv6 outside global unicast", false, false, []string{
			"::ffff:0:10.0.0.1", "1::1", "64:ff9c::1", "100:0:0:1::1", "200::1", "1000::1",
			"4000::1", "5f00::1", "8000::1", "c000::1", "e000::1", "f000::1", "f800::1", "fe00::1",
		}},
	}
	public, private := publicPolicy(), privatePolicy()
	for _, tc := range cases {
		for _, raw := range tc.addresses {
			address := netip.MustParseAddr(raw)
			if got := addressAllowed(public, address); got != tc.public {
				t.Errorf("%s %s: public policy = %v, want %v", tc.kind, raw, got, tc.public)
			}
			if got := addressAllowed(private, address); got != tc.private {
				t.Errorf("%s %s: private policy = %v, want %v", tc.kind, raw, got, tc.private)
			}
			for name, check := range map[string]struct {
				policy restream.DestinationPolicy
				want   bool
			}{"public": {public, tc.public}, "private": {private, tc.private}} {
				err := check.policy.DialControl()("tcp", net.JoinHostPort(raw, "4200"), nil)
				if (err == nil) != check.want || (err != nil && !errors.Is(err, restream.ErrDialBlocked)) {
					t.Errorf("%s %s: %s dial check = %v, want allowed %v", tc.kind, raw, name, err, check.want)
				}
			}
		}
	}
}

func TestAddressPoliciesRefuseZonesAndInvalidAddresses(t *testing.T) {
	for name, policy := range map[string]restream.DestinationPolicy{"public": publicPolicy(), "private": privatePolicy()} {
		for _, address := range []netip.Addr{{}, netip.MustParseAddr("2606:4700::1111%eth0"), netip.MustParseAddr("fd00::1%eth0")} {
			if addressAllowed(policy, address) {
				t.Errorf("%s policy allowed %q", name, address)
			}
		}
		for _, address := range []string{"[fe80::1%eth0]:443", "[fd00::1%eth0]:443", "name.example:443", "1.1.1.1"} {
			if err := policy.DialControl()("tcp", address, nil); !errors.Is(err, restream.ErrDialBlocked) {
				t.Errorf("%s policy dial check of %q = %v, want ErrDialBlocked", name, address, err)
			}
		}
	}
}

func TestAddressPoliciesIgnoreRestreamSettings(t *testing.T) {
	t.Setenv("RESTREAM_ALLOW_PRIVATE_DESTINATIONS", "true")
	t.Setenv("RESTREAM_ALLOWED_PRIVATE_CIDRS", "127.0.0.0/8,10.0.0.0/8")
	if addressAllowed(publicPolicy(), netip.MustParseAddr("10.0.0.1")) || addressAllowed(privatePolicy(), netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("restream settings changed which addresses a relay may use")
	}
}
