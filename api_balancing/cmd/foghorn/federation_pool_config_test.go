package main

import (
	"testing"

	"frameworks/api_balancing/internal/federation"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Federation runs only on this node's internal-CA identity; no setting admits
// it without one.
func TestFederationRequiresTheNodeIdentity(t *testing.T) {
	if err := federationIdentityMaterialError("/ca.crt", "/tls.crt", "/tls.key"); err != nil {
		t.Fatalf("complete identity refused: %v", err)
	}
	for _, tc := range []struct{ ca, cert, key, missing string }{
		{"", "/tls.crt", "/tls.key", "GRPC_TLS_CA_PATH"},
		{"/ca.crt", "", "/tls.key", "GRPC_TLS_CERT_PATH"},
		{"/ca.crt", "/tls.crt", " ", "GRPC_TLS_KEY_PATH"},
		{"", "", "", "GRPC_TLS_CA_PATH, GRPC_TLS_CERT_PATH, GRPC_TLS_KEY_PATH"},
	} {
		err := federationIdentityMaterialError(tc.ca, tc.cert, tc.key)
		if err == nil || err.Error() != "missing "+tc.missing {
			t.Fatalf("ca=%q cert=%q key=%q: err = %v, want missing %s", tc.ca, tc.cert, tc.key, err, tc.missing)
		}
	}
}

func TestFederationPoolCoversBulkListBudget(t *testing.T) {
	cfg := federationFoghornPoolConfig("service-token", logging.NewLogger(), false, "/ca.pem", "foghorn.internal", "/tls.crt", "/tls.key")
	if cfg.Timeout != federation.BulkListTimeout {
		t.Fatalf("federation pool timeout = %s, want bulk-list budget %s", cfg.Timeout, federation.BulkListTimeout)
	}
	if cfg.ServiceToken != "service-token" || cfg.CACertFile != "/ca.pem" || cfg.ServerName != "foghorn.internal" ||
		cfg.ClientCertFile != "/tls.crt" || cfg.ClientKeyFile != "/tls.key" {
		t.Fatalf("federation pool lost production identity or TLS config: %#v", cfg)
	}
}
