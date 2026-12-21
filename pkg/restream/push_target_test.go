package restream

import (
	"context"
	"errors"
	"net"
	"testing"
)

// A push target names a public server on any port. A name that only the
// connecting host's own resolver answers is refused without a lookup, whose
// result would tell the tenant whether the name exists there. Where the
// operator admits private destinations, such a name can be a customer's.
func TestPushTargetHostsAndPorts(t *testing.T) {
	_, private, _ := net.ParseCIDR("10.0.0.0/8")
	for _, tc := range []struct {
		raw                 string
		public, withPrivate bool
	}{
		{"rtmp://receiver.example:80/app/key", true, true},
		{"rtmp://receiver.example:8080/app/key", true, true},
		{"rtmps://receiver.example:443/app/key", true, true},
		{"srt://receiver.example:10080?streamid=x", true, true},
		{"rtmp://edge-ingest.example.frameworks.network/live/key", true, true},
		{"rtmp://receiver.internal:1935/app/key", false, true},
		{"rtmp://RECEIVER.INTERNAL./app/key", false, true},
		{"rtmp://receiver.localhost/app/key", false, false},
		{"rtmp://127.0.0.1:4242/app/key", false, false},
		{"rtmp://169.254.169.254:80/app/key", false, false},
		{"rtmp://metadata.google.internal:80/app/key", false, false},
	} {
		for name, check := range map[string]struct {
			policy DestinationPolicy
			ok     bool
		}{
			"public":  {DestinationPolicy{}, tc.public},
			"private": {DestinationPolicy{AllowPrivate: true}, tc.withPrivate},
			"cidr":    {DestinationPolicy{AllowedCIDRs: []*net.IPNet{private}}, tc.withPrivate},
		} {
			lookups := 0
			check.policy.LookupIP = func(context.Context, string) ([]net.IP, error) {
				lookups++
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			}
			parsed, err := ParsePushTargetURI(tc.raw, check.policy)
			if (err == nil) != check.ok {
				t.Errorf("%s: %q = %v when it is saved, want accepted=%v", name, tc.raw, err, check.ok)
			}
			if err == nil {
				err = check.policy.ValidateURI(t.Context(), parsed)
			}
			if (err == nil) != check.ok || errors.Is(err, ErrDestinationResolution) || (err != nil && lookups != 0) {
				t.Errorf("%s: %q = %v after %d lookups, want accepted=%v and no lookup for a refusal", name, tc.raw, err, lookups, check.ok)
			}
		}
	}
}
