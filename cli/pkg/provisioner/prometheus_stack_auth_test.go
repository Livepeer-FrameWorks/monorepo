package provisioner

import (
	"context"
	"strings"
	"testing"

	"frameworks/cli/pkg/credentials"
)

func alertmanagerTestHash(t *testing.T, password string) string {
	t.Helper()
	hash, err := credentials.AlertmanagerPasswordHash(password)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func metricsAuthRoleVars(t *testing.T, component string, env map[string]string, metadata map[string]any) (map[string]any, error) {
	t.Helper()
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["component"] = component
	metadata["platform_channel"] = "stable"
	artifacts := []string{component}
	if component == "vmagent" {
		artifacts = append(artifacts, NodeExporterArtifact)
	}
	return prometheusStackRoleVars(context.Background(), meshHost, ServiceConfig{EnvVars: env, Metadata: metadata}, alertingTestHelpers(t, artifacts...))
}

// VictoriaMetrics, vmauth's upstream, vmalert and Alertmanager listen on or
// dial the WireGuard address, so none renders without its credential.
func TestPrometheusStackRefusesComponentsWithoutMetricsCredentials(t *testing.T) {
	for _, tc := range []struct {
		component string
		env       map[string]string
		want      string
	}{
		{"victoriametrics", map[string]string{}, credentials.VictoriaMetricsAuthPasswordKey},
		{"victoriametrics", map[string]string{credentials.VictoriaMetricsAuthPasswordKey: "change-me"}, credentials.VictoriaMetricsAuthPasswordKey},
		{"vmauth", map[string]string{"VM_HTTP_AUTH_USERNAME": "telemetry", "VM_HTTP_AUTH_PASSWORD": "w", "VMAUTH_UPSTREAM_WRITE_URL": "http://victoriametrics.internal:8428/api/v1/write"}, credentials.VictoriaMetricsAuthPasswordKey},
		{"vmalert", map[string]string{credentials.AlertmanagerAuthPasswordKey: "am"}, credentials.VictoriaMetricsAuthPasswordKey},
		{"vmalert", map[string]string{credentials.VictoriaMetricsAuthPasswordKey: "vm"}, credentials.AlertmanagerAuthPasswordKey},
		{"alertmanager", map[string]string{}, credentials.AlertmanagerAuthPasswordHashKey},
		{"alertmanager", map[string]string{credentials.AlertmanagerAuthPasswordHashKey: "change-me"}, credentials.AlertmanagerAuthPasswordHashKey},
	} {
		_, err := metricsAuthRoleVars(t, tc.component, tc.env, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s with %v: err = %v, want a refusal naming %s", tc.component, keysOf(tc.env), err, tc.want)
		}
	}
}

func keysOf(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	return keys
}

func TestPrometheusStackRendersAlertmanagerFromScopedHash(t *testing.T) {
	hash := alertmanagerTestHash(t, "am-secret")
	vars, err := metricsAuthRoleVars(t, "alertmanager", map[string]string{
		credentials.AlertmanagerAuthPasswordHashKey: hash,
	}, nil)
	if err != nil {
		t.Fatalf("Alertmanager role could not render its scoped credentials: %v", err)
	}
	if vars["alertmanager_auth_password_bcrypt"] != hash {
		t.Fatal("Alertmanager role did not render the configured hash")
	}
}

func TestPrometheusStackRendersMetricsCredentials(t *testing.T) {
	hash := alertmanagerTestHash(t, "am-secret")
	env := map[string]string{
		credentials.VictoriaMetricsAuthPasswordKey:  "vm-secret",
		credentials.AlertmanagerAuthPasswordKey:     "am-secret",
		credentials.AlertmanagerAuthPasswordHashKey: hash,
		"VM_HTTP_AUTH_USERNAME":                     "telemetry",
		"VM_HTTP_AUTH_PASSWORD":                     "telemetry-secret",
		"VMAUTH_UPSTREAM_WRITE_URL":                 "http://victoriametrics.internal:8428/api/v1/write",
		"VMALERT_DATASOURCE_URL":                    "http://victoriametrics.internal:8428",
		"VMALERT_NOTIFIER_URL":                      "http://alertmanager.internal:9093",
	}
	want := map[string]map[string]any{
		"victoriametrics": {"victoriametrics_auth_username": "frameworks", "victoriametrics_auth_password": "vm-secret"},
		"vmauth":          {"vmauth_upstream_auth_username": "frameworks", "vmauth_upstream_auth_password": "vm-secret", "vmauth_username": "telemetry"},
		"vmalert": {
			"vmalert_datasource_auth_username": "frameworks", "vmalert_datasource_auth_password": "vm-secret",
			"vmalert_notifier_auth_username": "vmalert", "vmalert_notifier_auth_password": "am-secret",
		},
		"alertmanager": {"alertmanager_auth_username": "vmalert", "alertmanager_auth_password_bcrypt": hash},
	}
	for component, expected := range want {
		vars, err := metricsAuthRoleVars(t, component, env, nil)
		if err != nil {
			t.Fatalf("%s: %v", component, err)
		}
		for key, value := range expected {
			if got := vars[key]; got != value {
				t.Errorf("%s: %s = %#v, want %#v", component, key, got, value)
			}
		}
	}
	vars, err := metricsAuthRoleVars(t, "alertmanager", env, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range vars {
		if s, ok := value.(string); ok && s == "am-secret" {
			t.Fatalf("alertmanager role var %s carries the plaintext password; it holds only the hash", key)
		}
	}
}

// VictoriaMetrics and Alertmanager require basic auth on loopback too, so the
// host-local vmagent's scrape of them presents the credential.
func TestVMAgentScrapeOfVictoriaMetricsAndAlertmanagerCarriesBasicAuth(t *testing.T) {
	targets := []map[string]any{
		{"job_name": "victoriametrics", "targets": []string{"127.0.0.1:8428"}, "labels": map[string]string{"frameworks_service": "victoriametrics"}},
		{"job_name": "alertmanager", "targets": []string{"127.0.0.1:9093"}, "labels": map[string]string{"frameworks_service": "alertmanager"}},
		{"job_name": "node-exporter", "targets": []string{"127.0.0.1:9110"}, "labels": map[string]string{"frameworks_service": "node-exporter"}},
	}
	env := map[string]string{
		"VMAGENT_SCRAPE_VICTORIAMETRICS_PASSWORD": "vm-secret",
		"VMAGENT_SCRAPE_ALERTMANAGER_PASSWORD":    "am-secret",
	}
	vars, err := metricsAuthRoleVars(t, "vmagent", env, map[string]any{"scrape_targets": targets})
	if err != nil {
		t.Fatal(err)
	}
	rendered, ok := vars["vmagent_scrape_targets"].([]map[string]any)
	if !ok || len(rendered) != 3 {
		t.Fatalf("vmagent_scrape_targets = %#v", vars["vmagent_scrape_targets"])
	}
	wantAuth := map[string]map[string]any{
		"victoriametrics": {"username": "frameworks", "password": "vm-secret"},
		"alertmanager":    {"username": "vmalert", "password": "am-secret"},
	}
	for _, target := range rendered {
		job := target["job_name"].(string)
		auth, hasAuth := target["basic_auth"].(map[string]any)
		if want, ok := wantAuth[job]; ok {
			if !hasAuth || auth["username"] != want["username"] || auth["password"] != want["password"] {
				t.Errorf("%s scrape basic_auth = %#v, want %#v", job, target["basic_auth"], want)
			}
		} else if hasAuth {
			t.Errorf("%s scrape carries basic_auth it does not need", job)
		}
	}
	if _, has := targets[0]["basic_auth"]; has {
		t.Fatal("the metadata scrape targets were modified in place")
	}
	if _, err := metricsAuthRoleVars(t, "vmagent", map[string]string{}, map[string]any{"scrape_targets": targets}); err == nil {
		t.Fatal("vmagent rendered a VictoriaMetrics scrape without its password")
	}
}

func TestPrometheusStackRoleKeepsMetricsPasswordsOutOfArgvAndLogs(t *testing.T) {
	role := "ansible/collections/ansible_collections/frameworks/infra/roles/prometheus_stack/"
	vm := readRepoFile(t, role+"templates/victoriametrics.service.j2")
	if strings.Contains(vm, "httpAuth.password") || !strings.Contains(vm, "EnvironmentFile={{ victoriametrics_auth_env_path }}") || !strings.Contains(vm, "-envflag.enable") {
		t.Fatalf("VictoriaMetrics must read httpAuth_password from its env file, not argv:\n%s", vm)
	}
	vmalert := readRepoFile(t, role+"templates/vmalert.service.j2")
	if strings.Contains(vmalert, "basicAuth.password=") {
		t.Fatalf("vmalert passes a basic-auth password on the command line:\n%s", vmalert)
	}
	for _, flag := range []string{"-datasource.basicAuth.passwordFile=", "-remoteWrite.basicAuth.passwordFile=", "-remoteRead.basicAuth.passwordFile=", "-notifier.basicAuth.passwordFile="} {
		if !strings.Contains(vmalert, flag) {
			t.Errorf("vmalert unit lacks %s", flag)
		}
	}
	am := readRepoFile(t, role+"templates/alertmanager.service.j2")
	if !strings.Contains(am, "--web.config.file={{ alertmanager_web_config_path }}") {
		t.Fatalf("Alertmanager unit does not load its basic-auth web config:\n%s", am)
	}
	for file, needle := range map[string]string{
		"tasks/victoriametrics.yml": "  no_log: true\n  notify: victoriametrics restart",
		"tasks/alertmanager.yml":    "  no_log: true\n  notify: alertmanager restart",
		"tasks/vmalert.yml":         "  no_log: true\n  notify: vmalert restart",
	} {
		if !strings.Contains(readRepoFile(t, role+file), needle) {
			t.Errorf("%s does not keep the credential file out of logs", file)
		}
	}
}

// Every vmagent host holds vmauth's remote-write credential, so it must reach
// only the write path, never a VictoriaMetrics read or admin API.
func TestVMAuthWriteCredentialReachesOnlyWritePaths(t *testing.T) {
	role := "ansible/collections/ansible_collections/frameworks/infra/roles/prometheus_stack/"
	config := readRepoFile(t, role+"templates/vmauth.yml.j2")
	if !strings.Contains(config, "    password: {{ vmauth_password | to_json }}\n    url_map:\n      - src_paths: {{ vmauth_write_paths | to_json }}\n") {
		t.Fatalf("vmauth's basic-auth user is not confined to the write paths:\n%s", config)
	}
	if strings.Contains(config, "\n    url_prefix: {{ vmauth_upstream_url | to_json }}\n") {
		t.Fatalf("vmauth's basic-auth user proxies every path to VictoriaMetrics:\n%s", config)
	}
	if strings.Count(config, "headers: {{ vmauth_upstream_headers | to_json }}") != 2 {
		t.Fatalf("every vmauth route must present VictoriaMetrics' credential upstream:\n%s", config)
	}
	defaults := readRepoFile(t, role+"defaults/main.yml")
	if !strings.Contains(defaults, "vmauth_write_paths:\n  - /api/v1/write\n") {
		t.Fatalf("vmauth_write_paths must default to the remote-write path alone:\n%s", defaults)
	}
}
