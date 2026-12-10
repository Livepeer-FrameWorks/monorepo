package middleware

import "testing"

func TestIPRateLimitKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.7":          "203.0.113.7",
		"::ffff:203.0.113.7":   "203.0.113.7",
		"2001:db8:1:2:aaaa::1": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::9": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":      "2001:db8:1:3::/64",
		"fe80::1%eth0":         "fe80::/64",
		"unknown":              "unknown",
		"":                     "",
	}
	for in, want := range cases {
		if got := IPRateLimitKey(in); got != want {
			t.Errorf("IPRateLimitKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIPAuditPrefix(t *testing.T) {
	cases := map[string]string{
		"203.0.113.7":          "203.0.113.0/24",
		"::ffff:203.0.113.7":   "203.0.113.0/24",
		"2001:db8:1:2:aaaa::1": "2001:db8:1::/48",
		"garbage":              "",
	}
	for in, want := range cases {
		if got := IPAuditPrefix(in); got != want {
			t.Errorf("IPAuditPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}
