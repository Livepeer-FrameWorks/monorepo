package wgpolicy

import (
	"net"
	"strings"
	"testing"
)

func TestValidateForApply_KeepAliveBoundary(t *testing.T) {
	cases := []struct {
		name      string
		keepAlive int
		wantErr   bool
	}{
		{"zero is accepted", 0, false},
		{"positive is accepted", 25, false},
		{"negative is rejected", -1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := validBase(t)
			cfg.Peers[0].KeepAlive = c.keepAlive
			err := ValidateForApply(cfg)
			if c.wantErr && err == nil {
				t.Fatalf("KeepAlive=%d should be rejected", c.keepAlive)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("KeepAlive=%d should be accepted: %v", c.keepAlive, err)
			}
		})
	}
}

// WireGuard gives an address two peers claim to the one configured last, so
// which machine receives its traffic would depend on order.
func TestValidateForApply_AddressBelongsToOneMachine(t *testing.T) {
	second := func(t *testing.T, address string) Config {
		cfg := validBase(t)
		cfg.Peers = append(cfg.Peers, Peer{
			PublicKey:  mustGenKey(t).PublicKey(),
			Endpoint:   mustResolveUDP(t, "10.0.0.2:51820"),
			AllowedIPs: []net.IPNet{mustParseCIDR(t, "10.88.0.7/32"), mustParseCIDR(t, address)},
		})
		return cfg
	}
	if err := ValidateForApply(second(t, "10.88.0.8/32")); err != nil {
		t.Fatalf("peers with separate addresses: %v", err)
	}
	if err := ValidateForApply(second(t, "10.88.0.6/32")); err == nil || !strings.Contains(err.Error(), "10.88.0.6") {
		t.Fatalf("two peers with one address: %v, want a refusal naming it", err)
	}
	if err := ValidateForApply(second(t, "10.88.0.5/32")); err == nil || !strings.Contains(err.Error(), "10.88.0.5") {
		t.Fatalf("a peer with this machine's address: %v, want a refusal naming it", err)
	}
}
