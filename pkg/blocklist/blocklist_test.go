package blocklist

import (
	"net/netip"
	"testing"
)

func TestNormalize(t *testing.T) {
	cases := []struct {
		typ     Type
		in      string
		want    string
		wantErr bool
	}{
		{PublisherCIDR, "203.0.113.7", "203.0.113.7/32", false},
		{PublisherCIDR, "203.0.113.77/24", "203.0.113.0/24", false},
		{PublisherCIDR, "::ffff:203.0.113.7", "203.0.113.7/32", false},
		{PublisherCIDR, "::ffff:203.0.113.0/120", "203.0.113.0/24", false},
		{SignupCIDR, "2001:db8::1/48", "2001:db8::/48", false},
		{SignupCIDR, "not-an-ip", "", true},
		{TargetHost, " *.XtreamCast.co. ", "xtreamcast.co", false},
		{TargetHost, "xtreamcast.co:1935", "", true},
		{TargetHost, "2001:db8::5", "2001:db8::5", false},
		{EmailDomain, "Mailinator.COM", "mailinator.com", false},
		{Email, " Pirate+x@Gmail.com ", "pirate+x@gmail.com", false},
		{Email, "nodomain@", "", true},
		{WalletAddress, "0x52908400098527886e0f7030069857d2e4169ee7", "0x52908400098527886E0F7030069857D2E4169EE7", false},
		{WalletAddress, "0x123", "", true},
		{CardFingerprint, "Xt5EWLLDS7FJjR1c", "Xt5EWLLDS7FJjR1c", false},
		{CardFingerprint, "a b", "", true},
		{Type("bogus"), "x", "", true},
		{TargetHost, "  ", "", true},
	}
	for _, tc := range cases {
		got, err := Normalize(tc.typ, tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("Normalize(%s, %q) error = %v, wantErr %v", tc.typ, tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("Normalize(%s, %q) = %q, want %q", tc.typ, tc.in, got, tc.want)
		}
	}
}

func TestParseType(t *testing.T) {
	for _, typ := range Types {
		if got, err := ParseType(" " + string(typ) + " "); err != nil || got != typ {
			t.Fatalf("ParseType(%q) = %q, %v", typ, got, err)
		}
	}
	if _, err := ParseType("ip"); err == nil {
		t.Fatal("ParseType accepted an unknown type")
	}
}

func TestHostMatchesSuffixOnLabelBoundary(t *testing.T) {
	cases := []struct {
		entry, host string
		want        bool
	}{
		{"xtreamcast.co", "xtreamcast.co", true},
		{"xtreamcast.co", "live.XtreamCast.co.", true},
		{"xtreamcast.co", "notxtreamcast.co", false},
		{"xtreamcast.co", "xtreamcast.com", false},
		{"203.0.113.7", "203.0.113.7", true},
		{"203.0.113.7", "::ffff:203.0.113.7", true},
		{"", "anything", false},
	}
	for _, tc := range cases {
		if got := HostMatches(tc.entry, tc.host); got != tc.want {
			t.Fatalf("HostMatches(%q, %q) = %v, want %v", tc.entry, tc.host, got, tc.want)
		}
	}
	if !EmailDomainMatches("mailinator.com", "a@eu.mailinator.com") || EmailDomainMatches("mailinator.com", "a@example.com") {
		t.Fatal("EmailDomainMatches does not follow HostMatches")
	}
}

func TestDomainSuffixes(t *testing.T) {
	got := DomainSuffixes("A.b.Example.com.")
	want := []string{"a.b.example.com", "b.example.com", "example.com", "com"}
	if len(got) != len(want) {
		t.Fatalf("DomainSuffixes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DomainSuffixes = %v, want %v", got, want)
		}
	}
	if DomainSuffixes(" ") != nil {
		t.Fatal("DomainSuffixes of an empty host must be nil")
	}
}

func TestURIHost(t *testing.T) {
	cases := map[string]string{
		"rtmp://Live.XtreamCast.co/app/key":    "live.xtreamcast.co",
		"srt://ingest.example.com:9000?x=1":    "ingest.example.com",
		"rtmps://[2001:db8::1]:443/app/key":    "2001:db8::1",
		"https://cdn.example.com/a/index.m3u8": "cdn.example.com",
		"/srv/media/file.mp4":                  "",
		"ts-exec:ffmpeg -i x":                  "",
		"":                                     "",
	}
	for in, want := range cases {
		if got := URIHost(in); got != want {
			t.Fatalf("URIHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAddressInPrefixes(t *testing.T) {
	prefixes := []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}
	for _, addr := range []string{"203.0.113.9", "::ffff:203.0.113.9", "[2001:db8::7]", "2001:db8::7%eth0"} {
		if _, ok := AddressInPrefixes(prefixes, addr); !ok {
			t.Fatalf("%s should match", addr)
		}
	}
	for _, addr := range []string{"198.51.100.1", "", "localhost"} {
		if _, ok := AddressInPrefixes(prefixes, addr); ok {
			t.Fatalf("%s should not match", addr)
		}
	}
}
