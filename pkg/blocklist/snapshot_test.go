package blocklist

import "testing"

func TestSnapshotMatches(t *testing.T) {
	snapshot := NewSnapshot([]Entry{
		{ID: "net4", Type: PublisherCIDR, Value: "203.0.113.0/24"},
		{ID: "net6", Type: PublisherCIDR, Value: "2001:db8::/32"},
		{ID: "signup", Type: SignupCIDR, Value: "198.51.100.7/32"},
		{ID: "host", Type: TargetHost, Value: "pirate-cdn.example"},
		{ID: "ip", Type: TargetHost, Value: "192.0.2.9"},
		{ID: "bad", Type: PublisherCIDR, Value: "not-a-network"},
	})
	for _, tc := range []struct {
		t       Type
		address string
		want    string
	}{
		{PublisherCIDR, "203.0.113.200", "net4"},
		{PublisherCIDR, "::ffff:203.0.113.5", "net4"},
		{PublisherCIDR, "[2001:db8::1]", "net6"},
		{PublisherCIDR, "198.51.100.7", ""},
		{SignupCIDR, "198.51.100.7", "signup"},
		{PublisherCIDR, "", ""},
	} {
		got, _ := snapshot.MatchAddress(tc.t, tc.address)
		if got != tc.want {
			t.Errorf("MatchAddress(%s, %q) = %q, want %q", tc.t, tc.address, got, tc.want)
		}
	}
	for _, tc := range []struct {
		host string
		want string
	}{
		{"pirate-cdn.example", "host"},
		{"live.eu.pirate-cdn.example", "host"},
		{"notpirate-cdn.example", ""},
		{"192.0.2.9", "ip"},
		{"::ffff:192.0.2.9", "ip"},
		{"2.9", ""},
		{"", ""},
	} {
		got, _ := snapshot.MatchHost(TargetHost, tc.host)
		if got != tc.want {
			t.Errorf("MatchHost(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
	if snapshot.Len() != 5 {
		t.Fatalf("Len = %d, want 5", snapshot.Len())
	}
	var empty *Snapshot
	if _, ok := empty.MatchAddress(PublisherCIDR, "203.0.113.1"); ok {
		t.Fatal("nil snapshot matched")
	}
}
