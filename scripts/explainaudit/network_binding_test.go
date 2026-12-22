package main

import (
	"math/rand"
	"net/netip"
	"strings"
	"testing"
)

// Both sides of the sign-up network match are text the statement casts, so the bound address and the seeded
// networks must parse, or the lookup is never explained.
func TestSignupNetworkLookupBindsAndSeedsNetworks(t *testing.T) {
	b := &binder{s: &seeder{tables: map[string]*table{}}}
	text := `SELECT list.name FROM commodore.signup_network_lists list
WHERE EXISTS (SELECT 1 FROM unnest(list.networks) AS network WHERE network::cidr >>= $1::text::inet)`
	got := b.bind(text, []string{"address"}, []string{"text"})
	if _, err := netip.ParseAddr(got[0].Value); err != nil {
		t.Errorf("address bound to %q: %v", got[0].Value, err)
	}
	if plain := b.bind("SELECT $1::text", []string{"address"}, []string{"text"}); plain[0].Value != "audit" {
		t.Errorf("text without a network cast bound to %q", plain[0].Value)
	}

	lists := &table{qname: "commodore.signup_network_lists"}
	seeded := (&seeder{}).generate(rand.New(rand.NewSource(1)), lists, &column{name: "networks", format: "text[]", isArray: true, elemFormat: "text", notNull: true}, 0)
	networks := strings.Split(strings.Trim(*seeded, "{}"), ",")
	if len(networks) < 100 {
		t.Fatalf("seeded %d networks", len(networks))
	}
	for _, network := range networks {
		if prefix, err := netip.ParsePrefix(network); err != nil || prefix != prefix.Masked() {
			t.Fatalf("seeded network %q is no CIDR", network)
		}
	}
}
