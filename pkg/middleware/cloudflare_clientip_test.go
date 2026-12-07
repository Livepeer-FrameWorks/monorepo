package middleware

import "testing"

func TestCloudflareClientIdentity(t *testing.T) {
	tp, _ := ParseTrustedProxies("127.0.0.1/32")
	cases := []struct{ name, peer, xff, cf, want string }{
		{"cloudflare ipv4", "127.0.0.1:5000", "198.51.100.9, 173.245.48.5", "198.51.100.9", "198.51.100.9"},
		{"cloudflare ipv6", "127.0.0.1:5000", "2001:db8::9, 2400:cb00::5", "2001:db8::9", "2001:db8::9"},
		{"cloudflare direct", "173.245.48.5:5000", "", "2001:db8::9", "2001:db8::9"},
		{"spoofed direct", "127.0.0.1:5000", "203.0.113.7", "198.51.100.9", "203.0.113.7"},
		{"spoofed cf header", "127.0.0.1:5000", "173.245.48.5, 203.0.113.7", "198.51.100.9", "203.0.113.7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestFrom(t, tc.peer, tc.xff)
			req.Header.Set("CF-Connecting-IP", tc.cf)
			if got := ClientIPFromRequestWithTrust(req, tp); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
