package handlers

import (
	"testing"
)

func TestParseTransactionBaseUnits(t *testing.T) {
	// This is the authoritative money-comparison path (exact big.Int), so it
	// must reject anything that isn't a base-10 integer string outright rather
	// than coercing to a lossy value.
	got, err := parseTransactionBaseUnits("15000000000000000")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.String() != "15000000000000000" {
		t.Errorf("got %s, want 15000000000000000", got.String())
	}

	for _, bad := range []string{"", "abc", "1.5", "0x10", "1e9"} {
		if _, err := parseTransactionBaseUnits(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
