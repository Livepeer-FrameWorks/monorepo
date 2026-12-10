package provisioner

import "testing"

func TestServiceTokenRotationPeerGoesOnlyToReceivers(t *testing.T) {
	env := map[string]string{"SERVICE_TOKEN": "service-token", "SERVICE_TOKEN_ACCEPTED": "rotation-peer", "PORT": "3000"}
	for _, service := range []string{"commodore", "privateer", "deckhand", "foghorn", "periscope-metering"} {
		scoped := scopeProcessEnv(service, env)
		if scoped["SERVICE_TOKEN"] == "" || scoped["SERVICE_TOKEN_ACCEPTED"] != "rotation-peer" {
			t.Errorf("%s: token or rotation peer missing from scoped environment", service)
		}
	}
	for _, service := range []string{"chartroom", "livepeer-signer", "metabase", "livepeer-gateway", "steward", "network-observer"} {
		scoped := scopeProcessEnv(service, env)
		if _, ok := scoped["SERVICE_TOKEN_ACCEPTED"]; ok {
			t.Errorf("%s receives SERVICE_TOKEN_ACCEPTED without verifying service tokens", service)
		}
	}
}
