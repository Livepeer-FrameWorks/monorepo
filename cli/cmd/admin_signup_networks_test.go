package cmd

import (
	"strings"
	"testing"
	"time"
)

func TestSignupListRequestReadsNetworks(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	request, err := signupListRequest("shared-exits", strings.NewReader("# exits\n192.0.2.9\n\n198.51.100.7/24 # lab\n2001:db8::1\n"), "wave", "2d", now)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(request.GetNetworks(), " "); got != "192.0.2.9/32 198.51.100.0/24 2001:db8::1/128" {
		t.Fatalf("networks = %q", got)
	}
	if !request.GetExpiresAt().AsTime().Equal(now.Add(48 * time.Hour)) {
		t.Fatalf("expires = %v", request.GetExpiresAt().AsTime())
	}
}

func TestSignupListRequestRefusesBadInput(t *testing.T) {
	for name, tc := range map[string][3]string{
		"html error page": {"<html>\n192.0.2.9\n", "wave", "24h"},
		"empty file":      {"# nothing\n", "wave", "24h"},
		"no reason":       {"192.0.2.9\n", " ", "24h"},
		"no expiry":       {"192.0.2.9\n", "wave", ""},
		"long expiry":     {"192.0.2.9\n", "wave", "8d"},
		"zero expiry":     {"192.0.2.9\n", "wave", "0h"},
	} {
		if _, err := signupListRequest("shared-exits", strings.NewReader(tc[0]), tc[1], tc[2], time.Now()); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
