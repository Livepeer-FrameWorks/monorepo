package cmd

import (
	"context"
	"maps"
	"reflect"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
)

func webAppManifest(rootDomain string) *inventory.Manifest {
	return &inventory.Manifest{
		Profile:    "production",
		RootDomain: rootDomain,
		Hosts:      map[string]inventory.Host{"core-1": {Name: "core-1", ExternalIP: "10.0.0.1", Cluster: "core-eu"}},
		Clusters:   map[string]inventory.ClusterConfig{"core-eu": {}},
		Interfaces: map[string]inventory.ServiceConfig{
			"chartroom": {Enabled: true, Host: "core-1"},
			"foredeck":  {Enabled: true, Host: "core-1"},
			"logbook":   {Enabled: true, Host: "core-1"},
		},
	}
}

func webAppTasks(t *testing.T, manifest *inventory.Manifest) map[string]*orchestrator.Task {
	t.Helper()
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseAll})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	tasks := map[string]*orchestrator.Task{}
	for _, task := range plan.AllTasks {
		if _, ok := manifest.Interfaces[task.ServiceID]; ok {
			tasks[task.ServiceID] = task
		}
	}
	if len(tasks) != len(manifest.Interfaces) {
		t.Fatalf("planned %v, want a task for every interface", tasks)
	}
	return tasks
}

// webAppEnvs returns the env file of every web app, as provisioning writes it,
// and fails when an upgrade would write another one.
func webAppEnvs(t *testing.T, manifest *inventory.Manifest, sharedEnv map[string]string) map[string]map[string]string {
	t.Helper()
	rc := resolvedClusterWithEnv(manifest, sharedEnv)
	envs := map[string]map[string]string{}
	for app, task := range webAppTasks(t, manifest) {
		provisioned, err := renderTaskConfig(task, manifest, false, map[string]any{}, "", sharedEnv, nil, nil)
		if err != nil {
			t.Fatalf("provision render %s: %v", task.Name, err)
		}
		upgraded, upgradeTask, err := buildUpgradeTaskConfig(rc, manifest, manifest.Hosts[task.Host], task.ServiceID, task.Type, map[string]any{})
		if err != nil {
			t.Fatalf("upgrade render %s: %v", task.Name, err)
		}
		if !reflect.DeepEqual(provisioned.EnvVars, upgraded.EnvVars) {
			t.Fatalf("%s: an upgrade renders another env than provisioning:\n%v\n%v", task.Name, provisioned.EnvVars, upgraded.EnvVars)
		}
		if err := validateTaskServiceEnvContract(manifest, upgradeTask, upgraded); err != nil {
			t.Fatalf("upgrade contract %s: %v", task.Name, err)
		}
		envs[app] = provisioner.FinalServiceEnv(task.Type, manifest.Hosts[task.Host], upgraded)
	}
	return envs
}

var webAppAddressKeys = []string{
	"GATEWAY_PUBLIC_URL", "WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL", "FORMS_PUBLIC_URL",
	"STREAMING_INGEST_URL", "STREAMING_PLAY_URL", "STREAMING_EDGE_URL", "FROM_EMAIL", "ABUSE_EMAIL",
	"TURNSTILE_AUTH_SITE_KEY", "TURNSTILE_FORMS_SITE_KEY",
}

func assertWebAppAddresses(t *testing.T, app string, env, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for _, key := range webAppAddressKeys {
		if value, ok := env[key]; ok {
			got[key] = value
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s env:\n got %v\nwant %v", app, got, want)
	}
}

// A cluster's web apps get their public addresses from its root domain, on a
// first provision and on an upgrade alike.
func TestWebAppsGetTheirClustersPublicAddresses(t *testing.T) {
	for name, tc := range map[string]struct {
		root      string
		sharedEnv map[string]string
		chartroom map[string]string
		foredeck  map[string]string
		logbook   map[string]string
	}{
		"staging, nothing but the manifest and the operator's keys": {
			root: "staging.example.net",
			sharedEnv: map[string]string{
				"FROM_EMAIL":              "staging@example.net",
				"TURNSTILE_AUTH_SITE_KEY": "test-key",
			},
			chartroom: map[string]string{
				"GATEWAY_PUBLIC_URL":      "https://bridge.staging.example.net",
				"WEBAPP_PUBLIC_URL":       "https://chartroom.staging.example.net",
				"MARKETING_PUBLIC_URL":    "https://staging.example.net",
				"DOCS_PUBLIC_URL":         "https://logbook.staging.example.net",
				"STREAMING_INGEST_URL":    "https://edge-ingest.staging.example.net",
				"STREAMING_PLAY_URL":      "https://foghorn.staging.example.net",
				"STREAMING_EDGE_URL":      "https://edge-egress.staging.example.net",
				"ABUSE_EMAIL":             "abuse@staging.example.net",
				"TURNSTILE_AUTH_SITE_KEY": "test-key",
			},
			foredeck: map[string]string{
				"GATEWAY_PUBLIC_URL":   "https://bridge.staging.example.net",
				"WEBAPP_PUBLIC_URL":    "https://chartroom.staging.example.net",
				"MARKETING_PUBLIC_URL": "https://staging.example.net",
				"DOCS_PUBLIC_URL":      "https://logbook.staging.example.net",
				"FORMS_PUBLIC_URL":     "https://steward.staging.example.net",
				"FROM_EMAIL":           "staging@example.net",
				"ABUSE_EMAIL":          "abuse@staging.example.net",
			},
			logbook: map[string]string{
				"GATEWAY_PUBLIC_URL":      "https://bridge.staging.example.net",
				"WEBAPP_PUBLIC_URL":       "https://chartroom.staging.example.net",
				"MARKETING_PUBLIC_URL":    "https://staging.example.net",
				"DOCS_PUBLIC_URL":         "https://logbook.staging.example.net",
				"STREAMING_INGEST_URL":    "https://edge-ingest.staging.example.net",
				"STREAMING_PLAY_URL":      "https://foghorn.staging.example.net",
				"STREAMING_EDGE_URL":      "https://edge-egress.staging.example.net",
				"ABUSE_EMAIL":             "abuse@staging.example.net",
				"TURNSTILE_AUTH_SITE_KEY": "test-key",
			},
		},
		"production, with the public URLs in its env files": {
			root: "frameworks.network",
			sharedEnv: map[string]string{
				"GATEWAY_PUBLIC_URL":       "https://bridge.frameworks.network",
				"WEBAPP_PUBLIC_URL":        "https://chartroom.frameworks.network",
				"MARKETING_PUBLIC_URL":     "https://frameworks.network",
				"DOCS_PUBLIC_URL":          "https://logbook.frameworks.network",
				"FORMS_PUBLIC_URL":         "https://steward.frameworks.network",
				"STREAMING_INGEST_URL":     "https://edge-ingest.frameworks.network",
				"STREAMING_PLAY_URL":       "https://foghorn.frameworks.network",
				"STREAMING_EDGE_URL":       "https://edge-egress.frameworks.network",
				"FROM_EMAIL":               "info@frameworks.network",
				"TURNSTILE_AUTH_SITE_KEY":  "0x4AAAAAAB67ZUw9eL7UOhby",
				"TURNSTILE_FORMS_SITE_KEY": "0x4AAAAAAB67YslGZZNLRpPy",
			},
			chartroom: map[string]string{
				"GATEWAY_PUBLIC_URL":      "https://bridge.frameworks.network",
				"WEBAPP_PUBLIC_URL":       "https://chartroom.frameworks.network",
				"MARKETING_PUBLIC_URL":    "https://frameworks.network",
				"DOCS_PUBLIC_URL":         "https://logbook.frameworks.network",
				"STREAMING_INGEST_URL":    "https://edge-ingest.frameworks.network",
				"STREAMING_PLAY_URL":      "https://foghorn.frameworks.network",
				"STREAMING_EDGE_URL":      "https://edge-egress.frameworks.network",
				"ABUSE_EMAIL":             "abuse@frameworks.network",
				"TURNSTILE_AUTH_SITE_KEY": "0x4AAAAAAB67ZUw9eL7UOhby",
			},
			foredeck: map[string]string{
				"GATEWAY_PUBLIC_URL":       "https://bridge.frameworks.network",
				"WEBAPP_PUBLIC_URL":        "https://chartroom.frameworks.network",
				"MARKETING_PUBLIC_URL":     "https://frameworks.network",
				"DOCS_PUBLIC_URL":          "https://logbook.frameworks.network",
				"FORMS_PUBLIC_URL":         "https://steward.frameworks.network",
				"FROM_EMAIL":               "info@frameworks.network",
				"ABUSE_EMAIL":              "abuse@frameworks.network",
				"TURNSTILE_FORMS_SITE_KEY": "0x4AAAAAAB67YslGZZNLRpPy",
			},
			logbook: map[string]string{
				"GATEWAY_PUBLIC_URL":      "https://bridge.frameworks.network",
				"WEBAPP_PUBLIC_URL":       "https://chartroom.frameworks.network",
				"MARKETING_PUBLIC_URL":    "https://frameworks.network",
				"DOCS_PUBLIC_URL":         "https://logbook.frameworks.network",
				"STREAMING_INGEST_URL":    "https://edge-ingest.frameworks.network",
				"STREAMING_PLAY_URL":      "https://foghorn.frameworks.network",
				"STREAMING_EDGE_URL":      "https://edge-egress.frameworks.network",
				"ABUSE_EMAIL":             "abuse@frameworks.network",
				"TURNSTILE_AUTH_SITE_KEY": "0x4AAAAAAB67ZUw9eL7UOhby",
			},
		},
		"an operator's own address wins": {
			root: "example.net",
			sharedEnv: map[string]string{
				"FROM_EMAIL":      "hello@example.net",
				"ABUSE_EMAIL":     "legal@example.net",
				"DOCS_PUBLIC_URL": "https://docs.example.org",
			},
			chartroom: map[string]string{
				"GATEWAY_PUBLIC_URL":   "https://bridge.example.net",
				"WEBAPP_PUBLIC_URL":    "https://chartroom.example.net",
				"MARKETING_PUBLIC_URL": "https://example.net",
				"DOCS_PUBLIC_URL":      "https://docs.example.org",
				"STREAMING_INGEST_URL": "https://edge-ingest.example.net",
				"STREAMING_PLAY_URL":   "https://foghorn.example.net",
				"STREAMING_EDGE_URL":   "https://edge-egress.example.net",
				"ABUSE_EMAIL":          "legal@example.net",
			},
			foredeck: map[string]string{
				"GATEWAY_PUBLIC_URL":   "https://bridge.example.net",
				"WEBAPP_PUBLIC_URL":    "https://chartroom.example.net",
				"MARKETING_PUBLIC_URL": "https://example.net",
				"DOCS_PUBLIC_URL":      "https://docs.example.org",
				"FORMS_PUBLIC_URL":     "https://steward.example.net",
				"FROM_EMAIL":           "hello@example.net",
				"ABUSE_EMAIL":          "legal@example.net",
			},
			logbook: map[string]string{
				"GATEWAY_PUBLIC_URL":   "https://bridge.example.net",
				"WEBAPP_PUBLIC_URL":    "https://chartroom.example.net",
				"MARKETING_PUBLIC_URL": "https://example.net",
				"DOCS_PUBLIC_URL":      "https://docs.example.org",
				"STREAMING_INGEST_URL": "https://edge-ingest.example.net",
				"STREAMING_PLAY_URL":   "https://foghorn.example.net",
				"STREAMING_EDGE_URL":   "https://edge-egress.example.net",
				"ABUSE_EMAIL":          "legal@example.net",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sharedEnv := map[string]string{
				"BASEMAP_PROVIDER": "openfreemap", "BASEMAP_STYLE": "dark",
				"DATABASE_PASSWORD": "must-not-reach-a-web-app",
			}
			maps.Copy(sharedEnv, tc.sharedEnv)
			envs := webAppEnvs(t, webAppManifest(tc.root), sharedEnv)
			for app, env := range envs {
				if env["DATABASE_PASSWORD"] != "" {
					t.Errorf("%s got a backend secret", app)
				}
			}
			assertWebAppAddresses(t, "chartroom", envs["chartroom"], tc.chartroom)
			assertWebAppAddresses(t, "foredeck", envs["foredeck"], tc.foredeck)
			assertWebAppAddresses(t, "logbook", envs["logbook"], tc.logbook)
		})
	}
}

// What the container would refuse at start fails the preflight, before a
// running image is replaced.
func TestWebAppAddressesAreCheckedBeforeDeploying(t *testing.T) {
	valid := map[string]string{"BASEMAP_PROVIDER": "openfreemap", "BASEMAP_STYLE": "dark", "FROM_EMAIL": "info@example.net"}
	for name, tc := range map[string]struct {
		root, app, key, value string
	}{
		"no sender address":       {"example.net", "foredeck", "FROM_EMAIL", ""},
		"mailbox with a name":     {"example.net", "foredeck", "ABUSE_EMAIL", "Abuse <abuse@example.net>"},
		"script URL":              {"example.net", "chartroom", "GATEWAY_PUBLIC_URL", "javascript:alert(1)"},
		"no scheme":               {"example.net", "foredeck", "DOCS_PUBLIC_URL", "logbook.example.net"},
		"credentials in a URL":    {"example.net", "chartroom", "DOCS_PUBLIC_URL", "https://user:pw@logbook.example.net"},
		"query in a URL":          {"example.net", "foredeck", "FORMS_PUBLIC_URL", "https://steward.example.net/?a=b"},
		"Chartroom under a path":  {"example.net", "chartroom", "WEBAPP_PUBLIC_URL", "https://example.net/app"},
		"Logbook under a path":    {"example.net", "logbook", "DOCS_PUBLIC_URL", "https://example.net/docs"},
		"Logbook without a root":  {"", "logbook", "GATEWAY_PUBLIC_URL", ""},
		"manifest without a root": {"", "chartroom", "STREAMING_EDGE_URL", ""},
	} {
		t.Run(name, func(t *testing.T) {
			sharedEnv := maps.Clone(valid)
			sharedEnv[tc.key] = tc.value
			manifest := webAppManifest(tc.root)
			task := webAppTasks(t, manifest)[tc.app]
			if _, err := renderTaskConfig(task, manifest, false, map[string]any{}, "", sharedEnv, nil, nil); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("provision with %s=%q: got %v, want an error naming the variable", tc.key, tc.value, err)
			}
			config, upgradeTask, err := buildUpgradeTaskConfig(resolvedClusterWithEnv(manifest, sharedEnv), manifest, manifest.Hosts["core-1"], tc.app, tc.app, map[string]any{})
			if err == nil {
				err = validateTaskServiceEnvContract(manifest, upgradeTask, config)
			}
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("upgrade with %s=%q: got %v, want an error naming the variable", tc.key, tc.value, err)
			}
		})
	}
}

// The Go services that hand a public address to a user, an agent or a chat
// channel get their cluster's from the same source as the web apps.
func TestServicesGetTheirClustersPublicAddresses(t *testing.T) {
	keys := []string{
		"GATEWAY_PUBLIC_URL", "WEBAPP_PUBLIC_URL", "MARKETING_PUBLIC_URL", "DOCS_PUBLIC_URL",
		"BRAND_DOMAIN", "ABUSE_EMAIL", "SECURITY_POLICY_URL",
	}
	for name, tc := range map[string]struct {
		root      string
		sharedEnv map[string]string
		want      map[string]map[string]string
	}{
		"nothing but the manifest": {
			root: "staging.example.net",
			want: map[string]map[string]string{
				"bridge": {
					"GATEWAY_PUBLIC_URL":   "https://bridge.staging.example.net",
					"MARKETING_PUBLIC_URL": "https://staging.example.net",
					"DOCS_PUBLIC_URL":      "https://logbook.staging.example.net",
					"BRAND_DOMAIN":         "staging.example.net",
					"ABUSE_EMAIL":          "abuse@staging.example.net",
					"SECURITY_POLICY_URL":  "https://staging.example.net/security",
				},
				"skipper": {
					"WEBAPP_PUBLIC_URL":    "https://chartroom.staging.example.net",
					"MARKETING_PUBLIC_URL": "https://staging.example.net",
					"DOCS_PUBLIC_URL":      "https://logbook.staging.example.net",
					"BRAND_DOMAIN":         "staging.example.net",
					"SECURITY_POLICY_URL":  "https://staging.example.net/security",
				},
				"lookout": {"MARKETING_PUBLIC_URL": "https://staging.example.net"},
				"commodore": {
					"BRAND_DOMAIN":        "staging.example.net",
					"SECURITY_POLICY_URL": "https://staging.example.net/security",
				},
				"foghorn": {
					"BRAND_DOMAIN":        "staging.example.net",
					"SECURITY_POLICY_URL": "https://staging.example.net/security",
				},
			},
		},
		"an operator's own address wins": {
			root: "example.net",
			sharedEnv: map[string]string{
				"MARKETING_PUBLIC_URL": "https://www.example.org/",
				"DOCS_PUBLIC_URL":      "https://docs.example.org",
				"ABUSE_EMAIL":          "legal@example.net",
			},
			want: map[string]map[string]string{
				"bridge": {
					"GATEWAY_PUBLIC_URL":   "https://bridge.example.net",
					"MARKETING_PUBLIC_URL": "https://www.example.org/",
					"DOCS_PUBLIC_URL":      "https://docs.example.org",
					"BRAND_DOMAIN":         "example.net",
					"ABUSE_EMAIL":          "legal@example.net",
					"SECURITY_POLICY_URL":  "https://www.example.org/security",
				},
				"commodore": {"BRAND_DOMAIN": "example.net", "SECURITY_POLICY_URL": "https://www.example.org/security"},
			},
		},
		"an operator's own security policy wins": {
			root:      "example.net",
			sharedEnv: map[string]string{"SECURITY_POLICY_URL": "https://example.org/policy"},
			want: map[string]map[string]string{
				"commodore": {"BRAND_DOMAIN": "example.net", "SECURITY_POLICY_URL": "https://example.org/policy"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			manifest := webAppManifest(tc.root)
			// Commodore and Foghorn need a declared control cell.
			manifest.Services = map[string]inventory.ServiceConfig{"foghorn": {Enabled: true, Host: "core-1", Cluster: "core-eu"}}
			for service, want := range tc.want {
				task := &orchestrator.Task{Name: service, Type: service, ServiceID: service, Host: "core-1", ClusterID: "core-eu"}
				sharedEnv := map[string]string{
					"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": strings.Repeat("a1", 32),
					"FOGHORN_STATE_ENCRYPTION_KEY":     strings.Repeat("b2", 32),
				}
				maps.Copy(sharedEnv, tc.sharedEnv)
				env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", sharedEnv, nil, "native")
				if err != nil {
					t.Fatalf("%s: %v", service, err)
				}
				env = provisioner.FinalServiceEnv(task.Type, manifest.Hosts[task.Host], provisioner.ServiceConfig{EnvVars: env})
				got := map[string]string{}
				for _, key := range keys {
					if value, ok := env[key]; ok {
						got[key] = value
					}
				}
				if !maps.Equal(got, want) {
					t.Errorf("%s env:\n got %v\nwant %v", service, got, want)
				}
			}
		})
	}
}
