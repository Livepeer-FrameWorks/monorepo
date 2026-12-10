package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frameworks/cli/pkg/credentials"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
)

func metricsAuthManifest(withVMAuth bool) *inventory.Manifest {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"obs-1": {WireguardIP: "10.88.0.10"},
			"app-1": {WireguardIP: "10.88.0.11"},
		},
		Services: map[string]inventory.ServiceConfig{
			"commodore": {Enabled: true, Host: "app-1"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {Enabled: true, Host: "obs-1"},
			"alertmanager":    {Enabled: true, Host: "obs-1"},
			"vmalert":         {Enabled: true, Host: "obs-1"},
			"vmagent":         {Enabled: true, Hosts: []string{"obs-1", "app-1"}},
		},
	}
	if withVMAuth {
		manifest.Observability["vmauth"] = inventory.ServiceConfig{Enabled: true, Host: "obs-1"}
	}
	return manifest
}

func metricsAuthSharedEnv(t *testing.T) map[string]string {
	t.Helper()
	hash, err := credentials.AlertmanagerPasswordHash("am-secret")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		credentials.VictoriaMetricsAuthPasswordKey:  "vm-secret",
		credentials.AlertmanagerAuthPasswordKey:     "am-secret",
		credentials.AlertmanagerAuthPasswordHashKey: hash,
		"VM_HTTP_AUTH_USERNAME":                     "telemetry",
		"VM_HTTP_AUTH_PASSWORD":                     "telemetry-secret",
	}
}

func metricsAuthEnv(t *testing.T, manifest *inventory.Manifest, taskType, host string) map[string]string {
	t.Helper()
	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name: taskType + "@" + host, Type: taskType, ServiceID: taskType, Host: host,
	}, manifest, map[string]any{}, "", "", metricsAuthSharedEnv(t), nil, "native")
	if err != nil {
		t.Fatalf("%s on %s: %v", taskType, host, err)
	}
	return env
}

// Each metrics credential reaches only the components that present or check
// it; a platform service host never holds them.
func TestBuildServiceEnvVarsScopesMetricsCredentials(t *testing.T) {
	manifest := metricsAuthManifest(true)
	for _, tc := range []struct {
		taskType, host string
		keep, drop     []string
	}{
		{"commodore", "app-1", nil, []string{credentials.VictoriaMetricsAuthPasswordKey, credentials.AlertmanagerAuthPasswordKey, credentials.AlertmanagerAuthPasswordHashKey}},
		{"victoriametrics", "obs-1", []string{credentials.VictoriaMetricsAuthPasswordKey}, []string{credentials.AlertmanagerAuthPasswordKey, credentials.AlertmanagerAuthPasswordHashKey}},
		{"vmauth", "obs-1", []string{credentials.VictoriaMetricsAuthPasswordKey}, []string{credentials.AlertmanagerAuthPasswordKey, credentials.AlertmanagerAuthPasswordHashKey}},
		{"vmalert", "obs-1", []string{credentials.VictoriaMetricsAuthPasswordKey, credentials.AlertmanagerAuthPasswordKey}, []string{credentials.AlertmanagerAuthPasswordHashKey}},
		{"alertmanager", "obs-1", []string{credentials.AlertmanagerAuthPasswordHashKey}, []string{credentials.VictoriaMetricsAuthPasswordKey, credentials.AlertmanagerAuthPasswordKey}},
		{"vmagent", "app-1", nil, []string{credentials.VictoriaMetricsAuthPasswordKey, credentials.AlertmanagerAuthPasswordKey, credentials.AlertmanagerAuthPasswordHashKey, "VMAGENT_SCRAPE_VICTORIAMETRICS_PASSWORD", "VMAGENT_SCRAPE_ALERTMANAGER_PASSWORD"}},
	} {
		env := metricsAuthEnv(t, manifest, tc.taskType, tc.host)
		for _, key := range tc.keep {
			if env[key] == "" {
				t.Errorf("%s on %s lacks %s", tc.taskType, tc.host, key)
			}
		}
		for _, key := range tc.drop {
			if value, ok := env[key]; ok {
				t.Errorf("%s on %s holds %s=%q", tc.taskType, tc.host, key, value)
			}
		}
	}
}

func TestAlertmanagerRejectsMismatchedSharedCredentialsBeforeScoping(t *testing.T) {
	sharedEnv := metricsAuthSharedEnv(t)
	for _, password := range []string{"", "mismatched"} {
		sharedEnv[credentials.AlertmanagerAuthPasswordKey] = password
		_, err := buildServiceEnvVars(&orchestrator.Task{
			Name: "alertmanager", Type: "alertmanager", ServiceID: "alertmanager", Host: "obs-1",
		}, metricsAuthManifest(true), nil, "", "", sharedEnv, nil, "native")
		if err == nil || !strings.Contains(err.Error(), credentials.AlertmanagerAuthPasswordHashKey) {
			t.Errorf("expected a refusal for missing or mismatched credentials, got %v", err)
		}
	}
}

func TestVMAgentGetsScrapeCredentialsOnlyForColocatedServers(t *testing.T) {
	env := metricsAuthEnv(t, metricsAuthManifest(true), "vmagent", "obs-1")
	if env["VMAGENT_SCRAPE_VICTORIAMETRICS_PASSWORD"] != "vm-secret" || env["VMAGENT_SCRAPE_ALERTMANAGER_PASSWORD"] != "am-secret" {
		t.Fatalf("vmagent beside VictoriaMetrics and Alertmanager lacks their scrape passwords: %v", env)
	}
	// With vmauth the agent writes with vmauth's write-only credential.
	if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] != "telemetry" || env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] != "telemetry-secret" {
		t.Fatalf("vmagent behind vmauth writes as %q", env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"])
	}
}

// Without vmauth the agent writes to VictoriaMetrics, which accepts only its
// own credential.
func TestVMAgentWritingDirectlyPresentsVictoriaMetricsCredential(t *testing.T) {
	env := metricsAuthEnv(t, metricsAuthManifest(false), "vmagent", "app-1")
	if !strings.HasPrefix(env["VMAGENT_REMOTE_WRITE_URL"], "http://victoriametrics.internal:") {
		t.Fatalf("VMAGENT_REMOTE_WRITE_URL = %q, want VictoriaMetrics", env["VMAGENT_REMOTE_WRITE_URL"])
	}
	if env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"] != credentials.VictoriaMetricsAuthUsername || env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"] != "vm-secret" {
		t.Fatalf("direct remote write presents %q/%q, want VictoriaMetrics' credential",
			env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"], env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"])
	}
}

func TestClusterSecretsGenerateMetricsAuthWritesAConsistentHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.env")
	cmd := newClusterSecretsGenerateMetricsAuthCmd()
	cmd.SetArgs([]string{"--out", path})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(payload), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			values[key] = value
		}
	}
	if err := credentials.ValidateVictoriaMetricsAuth(values[credentials.VictoriaMetricsAuthPasswordKey]); err != nil {
		t.Fatal(err)
	}
	if err := credentials.ValidateAlertmanagerAuth(values[credentials.AlertmanagerAuthPasswordKey], values[credentials.AlertmanagerAuthPasswordHashKey]); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Execute(); err == nil {
		t.Fatal("generator overwrote an existing secret fragment")
	}
}
