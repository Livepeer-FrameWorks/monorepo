package cmd

import (
	"testing"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
)

// Root on a host that runs only a service or an auxiliary app must not yield
// the secrets other principals' data-plane credentials derive from.
func TestBuildServiceEnvVarsDropsInfraOnlySecrets(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Services: map[string]inventory.ServiceConfig{
			"listmonk": {Enabled: true},
		},
	}
	shared := map[string]string{"SERVICE_TOKEN": "keep"}
	cluster := map[string]map[string]string{"core": {}}
	for _, key := range credentials.InfraOnlySecretKeys() {
		shared[key] = "shared-" + key
		cluster["core"][key] = "cluster-" + key
	}
	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "listmonk", Type: "listmonk", ServiceID: "listmonk", ClusterID: "core",
	}, manifest, map[string]any{}, "", "", shared, cluster, "native")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range credentials.InfraOnlySecretKeys() {
		if value, ok := env[key]; ok {
			t.Fatalf("service env carries infrastructure-only secret %s=%q", key, value)
		}
	}
	if env["SERVICE_TOKEN"] != "keep" {
		t.Fatalf("SERVICE_TOKEN = %q, want the shared value", env["SERVICE_TOKEN"])
	}
}
