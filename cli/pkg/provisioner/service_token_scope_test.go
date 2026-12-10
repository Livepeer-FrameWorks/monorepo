package provisioner

import "testing"

// pkg/auth reads SERVICE_TOKEN_ACCEPTED outside the typed configuration, so it
// travels with SERVICE_TOKEN and nowhere else.
func TestServiceTokenRotationPeerFollowsServiceToken(t *testing.T) {
	env := map[string]string{"SERVICE_TOKEN": "service-token", "SERVICE_TOKEN_ACCEPTED": "rotation-peer", "PORT": "3000"}
	for _, service := range []string{"commodore", "privateer", "livepeer-gateway"} {
		scoped := scopeProcessEnv(service, env)
		if scoped["SERVICE_TOKEN"] == "" || scoped["SERVICE_TOKEN_ACCEPTED"] != "rotation-peer" {
			t.Errorf("%s env = %v, want SERVICE_TOKEN and its rotation peer", service, scoped)
		}
	}
	for _, service := range []string{"chartroom", "livepeer-signer", "metabase"} {
		scoped := scopeProcessEnv(service, env)
		if _, ok := scoped["SERVICE_TOKEN_ACCEPTED"]; ok {
			t.Errorf("%s holds SERVICE_TOKEN_ACCEPTED without reading SERVICE_TOKEN: %v", service, scoped)
		}
	}
}
