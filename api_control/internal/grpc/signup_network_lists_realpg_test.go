//go:build schema_verify

package grpc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
)

func TestSignupNetworkListMatching_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	ctx := t.Context()
	q := commodoredb.New(db)
	set := func(name string, expires time.Time, networks ...string) {
		t.Helper()
		row, err := q.SetSignupNetworkList(ctx, commodoredb.SetSignupNetworkListParams{
			Name: name, Networks: networks, Reason: "test", UpdatedBy: "operator", ExpiresAt: expires,
		})
		if err != nil {
			t.Fatal(err)
		}
		if int(row.NetworkCount) != len(networks) {
			t.Fatalf("%s has %d networks, want %d", name, row.NetworkCount, len(networks))
		}
	}
	match := func(address string) string {
		t.Helper()
		name, err := listedSignupNetwork(ctx, q, address)
		if err != nil {
			t.Fatalf("match %s: %v", address, err)
		}
		return name
	}
	future := time.Now().Add(time.Hour)
	set("exits", future, "192.0.2.9/32", "198.51.100.0/24", "2001:db8::/32")
	set("stale", time.Now().Add(-time.Minute), "203.0.113.0/24")

	for address, want := range map[string]string{
		"192.0.2.9": "exits", "::ffff:192.0.2.9": "exits", "192.0.2.10": "",
		"198.51.100.200": "exits", "198.51.101.1": "",
		"2001:db8:1::5": "exits", "2001:db9::5": "",
		"203.0.113.4": "",
	} {
		if got := match(address); got != want {
			t.Errorf("%s matched %q, want %q", address, got, want)
		}
	}

	set("exits", future, "192.0.2.10/32")
	if got := match("192.0.2.9"); got != "" {
		t.Errorf("a replaced list still matches its old network: %q", got)
	}
	if got := match("192.0.2.10"); got != "exits" {
		t.Errorf("a replaced list does not match its new network: %q", got)
	}
	if _, err := q.DeleteSignupNetworkList(ctx, "exits"); err != nil {
		t.Fatal(err)
	}
	if got := match("192.0.2.10"); got != "" {
		t.Errorf("a removed list still matches: %q", got)
	}
	if _, err := q.DeleteSignupNetworkList(ctx, "exits"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("second removal = %v, want no rows", err)
	}
}
