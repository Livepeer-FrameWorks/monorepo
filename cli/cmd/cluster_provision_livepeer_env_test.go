package cmd

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
)

const testSystemTenantID = "5eed517e-ba5e-da7a-517e-ba5eda7a0001"

// gatewayRuntimeData is the Quartermaster-resolved identity every real gateway
// render has: the system tenant that owns platform clusters.
func gatewayRuntimeData() map[string]any {
	return map[string]any{"system_tenant_id": testSystemTenantID}
}

// A gateway render without a resolvable owner tenant is refused: go-livepeer
// exits at startup when Decklog is set without FRAMEWORKS_CLUSTER_OWNER_TENANT_ID.
// `--only-services livepeer-gateway-*` runs no Quartermaster bootstrap, so it
// must read the owners from the running Quartermaster before rendering.
func TestGatewayRenderRequiresResolvedOwnerTenant(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:  "dev",
		Hosts:    map[string]inventory.Host{"gw-eu-1": {Cluster: "staging-media-eu"}, "core-1": {Cluster: "staging-core"}},
		Clusters: map[string]inventory.ClusterConfig{"staging-media-eu": {Name: "Staging Media EU"}, "tenant-media": {Name: "Tenant", OwnerTenant: "acme"}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: []string{"gw-eu-1"}, Cluster: "staging-media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"gw-eu-1"}, Cluster: "staging-media-eu"},
			"quartermaster":       {Enabled: true, Host: "core-1"},
		},
	}
	task := &orchestrator.Task{Name: "livepeer-gateway-eu@gw-eu-1", Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: "gw-eu-1", ClusterID: "staging-media-eu", Phase: orchestrator.PhaseApplications}
	_, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", map[string]string{}, nil, "native")
	if err == nil || !strings.Contains(err.Error(), "FRAMEWORKS_CLUSTER_OWNER_TENANT_ID") {
		t.Fatalf("gateway rendered without an owner tenant: err = %v", err)
	}
	env, err := buildServiceEnvVars(task, manifest, map[string]any{"owner_tenant_ids_by_alias": map[string]string{"frameworks": testSystemTenantID}}, "", "", map[string]string{}, nil, "native")
	if err != nil || env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"] != testSystemTenantID {
		t.Fatalf("resolved owner = %q (err %v), want the system tenant", env["FRAMEWORKS_CLUSTER_OWNER_TENANT_ID"], err)
	}
	tenantTask := *task
	tenantTask.ClusterID = "tenant-media"
	if _, tenantErr := buildServiceEnvVars(&tenantTask, manifest, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native"); tenantErr == nil {
		t.Fatal("a tenant-owned cluster's gateway was attributed to the system tenant")
	}

	plan := &orchestrator.ExecutionPlan{Batches: [][]*orchestrator.Task{
		{{Name: "quartermaster", Type: "quartermaster", ServiceID: "quartermaster"}},
		{task},
	}}
	if provisionNeedsExistingClusterOwners(plan) {
		t.Fatal("a provision that runs the Quartermaster bootstrap pre-resolved owners it resolves itself")
	}
	targeted, err := filterProvisionPlan(plan, []string{"livepeer-gateway-eu"})
	if err != nil {
		t.Fatal(err)
	}
	if !provisionNeedsExistingClusterOwners(targeted) {
		t.Fatal("--only-services livepeer-gateway-eu renders gateways without resolving cluster owners")
	}
}

func TestBuildServiceEnvVarsMapsLivepeerRPCFromNetworkEnv(t *testing.T) {
	envFile := writeTestEnvFile(t, "ARBITRUM_RPC_ENDPOINT=https://arb.example\n")

	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{envFile},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Config: map[string]string{
					"network": "arbitrum-one-mainnet",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["eth_url"]; got != "https://arb.example" {
		t.Fatalf("expected eth_url from ARBITRUM_RPC_ENDPOINT, got %q", got)
	}
}

func TestBuildServiceEnvVarsWiresOrchHealthRedisForGateway(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {Labels: map[string]string{"region": "media-eu-1"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{
					{Name: "foghorn", Cluster: "media-eu-1", Host: "regional-eu-1", Port: 6379},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway-eu": {
				Enabled: true,
				Deploy:  "livepeer-gateway",
				Hosts:   []string{"regional-eu-1"},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway-eu@regional-eu-1",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway-eu",
		Host:      "regional-eu-1",
		ClusterID: "media-eu-1",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["FRAMEWORKS_ORCH_HEALTH_REDIS_URL"]; got != "redis://127.0.0.1:6379" {
		t.Fatalf("expected gateway orch-health Redis to point at region-local instance, got %q", got)
	}
	if got := env["FRAMEWORKS_GATEWAY_REGION"]; got != "media-eu-1" {
		t.Fatalf("expected gateway region to scope orch health/perf state, got %q", got)
	}
}

func TestBuildServiceEnvVarsWiresOrchHealthSentinelAndPerfWeightsForGateway(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {Labels: map[string]string{"region": "media-eu-1"}},
			"regional-eu-2": {Labels: map[string]string{"region": "media-eu-1"}},
			"regional-eu-3": {Labels: map[string]string{"region": "media-eu-1"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{
					{
						Name:       "foghorn",
						Cluster:    "media-eu-1",
						Mode:       "sentinel",
						Host:       "regional-eu-1",
						Port:       6379,
						MasterName: "foghorn",
						Sentinels: []inventory.RedisSentinelNode{
							{Host: "regional-eu-1", Port: 26379},
							{Host: "regional-eu-2", Port: 26379},
							{Host: "regional-eu-3", Port: 26379},
						},
					},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway-eu": {
				Enabled: true,
				Deploy:  "livepeer-gateway",
				Hosts:   []string{"regional-eu-1"},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway-eu@regional-eu-1",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway-eu",
		Host:      "regional-eu-1",
		ClusterID: "media-eu-1",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["FRAMEWORKS_ORCH_HEALTH_REDIS_SENTINEL_ADDRS"]; got == "" {
		t.Fatal("expected gateway orch-health to receive Sentinel addrs")
	}
	if got := env["FRAMEWORKS_ORCH_HEALTH_REDIS_MASTER_NAME"]; got != "foghorn" {
		t.Fatalf("expected Sentinel master name foghorn, got %q", got)
	}
	if got := env["FRAMEWORKS_GATEWAY_REGION"]; got != "media-eu-1" {
		t.Fatalf("expected gateway region to scope orch health/perf state, got %q", got)
	}
	// Perf-dominant selection weights, stake demoted, summing to 1.
	if got := env["FRAMEWORKS_SELECT_PERF_WEIGHT"]; got != "0.5" {
		t.Fatalf("expected perf weight 0.5, got %q", got)
	}
	if got := env["FRAMEWORKS_SELECT_STAKE_WEIGHT"]; got != "0.2" {
		t.Fatalf("expected stake weight demoted to 0.2, got %q", got)
	}
}

func TestBuildServiceEnvVarsInjectsGeoIPForAliasedLivepeerGateway(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		GeoIP: &inventory.GeoIPConfig{
			Enabled:    true,
			RemotePath: "/usr/share/GeoIP/GeoLite2-City.mmdb",
			Services:   []string{"livepeer-gateway-eu"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway-eu": {
				Enabled: true,
				Deploy:  "livepeer-gateway",
				Hosts:   []string{"regional-eu-1"},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway@regional-eu-1",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway-eu",
		Host:      "regional-eu-1",
	}, manifest, gatewayRuntimeData(), "", "", nil, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["GEOIP_MMDB_PATH"]; got != "/usr/share/GeoIP/GeoLite2-City.mmdb" {
		t.Fatalf("GEOIP_MMDB_PATH = %q, want /usr/share/GeoIP/GeoLite2-City.mmdb", got)
	}
}

func TestBuildServiceEnvVarsPrefersExplicitLivepeerConfig(t *testing.T) {
	envFile := writeTestEnvFile(t, "ARBITRUM_RPC_ENDPOINT=https://arb.example\n")

	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{envFile},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Config: map[string]string{
					"network": "arbitrum-one-mainnet",
					"eth_url": "https://override.example",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["eth_url"]; got != "https://override.example" {
		t.Fatalf("expected explicit eth_url override, got %q", got)
	}
}

func TestBuildServiceEnvVarsMapsLivepeerUppercaseAliases(t *testing.T) {
	envFile := writeTestEnvFile(t, ""+
		"ARBITRUM_RPC_ENDPOINT=https://arb.example\n"+
		"LIVEPEER_ETH_ACCT_ADDR=0xabc123\n"+
		"LIVEPEER_ORCH_WEBHOOK_URL=https://orch.example\n"+
		"LIVEPEER_REMOTE_SIGNER_URL=https://signer.example\n"+
		"LIVEPEER_AUTH_WEBHOOK_URL=https://auth.example\n")

	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{envFile},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Config: map[string]string{
					"network": "arbitrum-one-mainnet",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["eth_acct_addr"]; got != "0xabc123" {
		t.Fatalf("expected eth_acct_addr from LIVEPEER_ETH_ACCT_ADDR, got %q", got)
	}
	if got := env["orch_webhook_url"]; got != "https://orch.example" {
		t.Fatalf("expected orch_webhook_url from LIVEPEER_ORCH_WEBHOOK_URL, got %q", got)
	}
	if got := env["remote_signer_url"]; got != "https://signer.example" {
		t.Fatalf("expected remote_signer_url from LIVEPEER_REMOTE_SIGNER_URL, got %q", got)
	}
	if got := env["auth_webhook_url"]; got != "https://auth.example" {
		t.Fatalf("expected auth_webhook_url from LIVEPEER_AUTH_WEBHOOK_URL, got %q", got)
	}
	if got := env["gateway_host"]; got != "" {
		t.Fatalf("gateway_host must not be populated from shared env aliases, got %q", got)
	}
}

func TestBuildServiceEnvVarsPreservesExplicitLivepeerGatewayHostConfig(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Config: map[string]string{
					"gateway_host": "livepeer.manual.example",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
		ClusterID: "media-central-primary",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["gateway_host"]; got != "livepeer.manual.example" {
		t.Fatalf("expected explicit gateway_host config to be preserved, got %q", got)
	}
}

func TestBuildServiceEnvVarsDoesNotDefaultGatewayHost(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Config: map[string]string{
					"network": "arbitrum-one-mainnet",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
		ClusterID: "media-central-primary",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["gateway_host"]; got != "" {
		t.Fatalf("gateway_host must not be auto-derived for an M:N gateway pool, got %q", got)
	}
}

func TestBuildServiceEnvVarsIgnoresSharedLivepeerGatewayHostAlias(t *testing.T) {
	envFile := writeTestEnvFile(t, "LIVEPEER_GATEWAY_HOST=livepeer.frameworks.network\n")

	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
		ClusterID: "media-central-primary",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["gateway_host"]; got != "" {
		t.Fatalf("gateway_host must not be imported from shared env aliases, got %q", got)
	}
}

func TestBuildServiceEnvVarsSelectsLivepeerRPCPoolByGatewayHostOrder(t *testing.T) {
	envFile := writeTestEnvFile(t, ""+
		"LIVEPEER_ETH_URLS=https://rpc-one.example,https://rpc-two.example\n"+
		"LIVEPEER_ETH_ACCT_ADDR=0xabc123\n"+
		"LIVEPEER_ETH_KEYSTORE_B64=e30=\n"+
		"LIVEPEER_AUTH_WEBHOOK_URL=http://foghorn-cell.internal:18008/webhooks/livepeer/auth\n")

	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Hosts:   []string{"gateway-a", "gateway-b"},
				Config: map[string]string{
					"network": "arbitrum-one-mainnet",
				},
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway@gateway-b",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
		Host:      "gateway-b",
		ClusterID: "media-central-primary",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["eth_url"]; got != "https://rpc-two.example" {
		t.Fatalf("expected second gateway to use second RPC URL, got %q", got)
	}
}

func TestBuildServiceEnvVarsLivepeerGatewayRuntimeDefaults(t *testing.T) {
	envFile := writeTestEnvFile(t, ""+
		"LIVEPEER_ETH_URLS=https://rpc-one.example\n"+
		"LIVEPEER_ETH_ACCT_ADDR=0xabc123\n"+
		"LIVEPEER_ETH_KEYSTORE_B64=e30=\n"+
		"LIVEPEER_AUTH_WEBHOOK_URL=http://foghorn-cell.internal:18008/webhooks/livepeer/auth\n")

	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Clusters: map[string]inventory.ClusterConfig{
			"core-central-primary": {Name: "Core Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Host:    "central-eu-1",
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "livepeer-gateway",
		Type:      "livepeer-gateway",
		ServiceID: "livepeer-gateway",
		Host:      "central-eu-1",
		ClusterID: "core-central-primary",
	}, manifest, gatewayRuntimeData(), "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	want := map[string]string{
		"network":                "arbitrum-one-mainnet",
		"http_addr":              "127.0.0.1:8935",
		"http_ingest":            "true",
		"cli_addr":               "127.0.0.1:7935",
		"trusted_proxy_cidrs":    "127.0.0.1/32,::1/128",
		"rtmp_addr":              "127.0.0.1:1936",
		"max_sessions":           "500",
		"max_price_per_unit":     "1200",
		"pixels_per_unit":        "1",
		"max_ticket_ev":          "3000000000000",
		"deposit_multiplier":     "1",
		"block_polling_interval": "20",
		"eth_url":                "https://rpc-one.example",
	}
	for key, wantValue := range want {
		if got := env[key]; got != wantValue {
			t.Fatalf("%s got %q, want %q", key, got, wantValue)
		}
	}
}

func TestValidateLivepeerProductionEnv(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "production"}
	valid := map[string]string{
		"cli_addr": "127.0.0.1:7935", "http_addr": "127.0.0.1:8935",
		"trusted_proxy_cidrs": "127.0.0.1/32,::1/128", "eth_acct_addr": "0xabc",
		"keystore_path":    "/var/lib/frameworks/livepeer-gateway/keystore/key.json",
		"auth_webhook_url": "http://foghorn.internal:18008/webhooks/livepeer/auth",
	}
	if err := validateLivepeerProductionEnv(manifest, nil, "livepeer-gateway", valid); err != nil {
		t.Fatalf("valid gateway rejected: %v", err)
	}
	for name, mutate := range map[string]func(map[string]string){
		"public http":     func(env map[string]string) { env["http_addr"] = "0.0.0.0:8935" },
		"public cli":      func(env map[string]string) { env["cli_addr"] = ":7935" },
		"untrusted proxy": func(env map[string]string) { env["trusted_proxy_cidrs"] = "10.0.0.0/8" },
		"missing key":     func(env map[string]string) { delete(env, "keystore_path") },
		"no auth":         func(env map[string]string) { delete(env, "auth_webhook_url") },
		"deferred signer": func(env map[string]string) { env["remote_signer_url"] = "http://signer.internal:18016" },
	} {
		t.Run(name, func(t *testing.T) {
			env := maps.Clone(valid)
			mutate(env)
			if err := validateLivepeerProductionEnv(manifest, nil, "livepeer-gateway", env); err == nil {
				t.Fatal("insecure production gateway accepted")
			}
		})
	}
}

func TestValidateLivepeerSignerProductionEnv(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"signer-1": {WireguardIP: "10.88.0.9"},
		},
	}
	task := &orchestrator.Task{Host: "signer-1"}
	valid := map[string]string{
		"cli_addr": "127.0.0.1:3935", "http_addr": "10.88.0.9:18016",
		"keystore_path": "/var/lib/frameworks/livepeer-signer/keystore/key.json",
		"eth_password":  "/var/lib/frameworks/livepeer-signer/eth-password",
		"eth_url":       "https://rpc.example",
	}
	if err := validateLivepeerProductionEnv(manifest, task, "livepeer-signer", valid); err != nil {
		t.Fatalf("valid signer rejected: %v", err)
	}
	for name, mutate := range map[string]func(map[string]string){
		"public cli":       func(env map[string]string) { env["cli_addr"] = ":3935" },
		"missing key":      func(env map[string]string) { delete(env, "keystore_path") },
		"missing password": func(env map[string]string) { delete(env, "eth_password") },
		"missing rpc":      func(env map[string]string) { delete(env, "eth_url") },
		"wrong bind":       func(env map[string]string) { env["http_addr"] = "10.88.0.10:18016" },
		"no auth":          func(env map[string]string) { env["remote_signer_allow_no_auth"] = "true" },
	} {
		t.Run(name, func(t *testing.T) {
			env := maps.Clone(valid)
			mutate(env)
			if err := validateLivepeerProductionEnv(manifest, task, "livepeer-signer", env); err == nil {
				t.Fatal("insecure production signer accepted")
			}
		})
	}
}

func TestNormalizeLivepeerSignerRuntimeContract(t *testing.T) {
	env := map[string]string{
		"LIVEPEER_REMOTE_SIGNER_HEADERS":         "Authorization: Bearer test",
		"LIVEPEER_REMOTE_SIGNER_WEBHOOK_URL":     "https://auth.example",
		"LIVEPEER_REMOTE_SIGNER_WEBHOOK_HEADERS": "X-Test: yes",
	}
	normalizeServiceEnvVars("livepeer-signer", env)
	if env["cli_addr"] != "127.0.0.1:3935" ||
		env["remote_signer_headers"] == "" || env["remote_signer_webhook_url"] == "" || env["remote_signer_webhook_headers"] == "" {
		t.Fatalf("incomplete signer runtime normalization: %#v", env)
	}
}

func TestRestrictClusterAccessSecretsScopesLivepeerKeystore(t *testing.T) {
	for _, service := range []string{"foghorn", "purser", "mistserver", "helmsman"} {
		env := map[string]string{
			"LIVEPEER_ETH_KEYSTORE_B64": "key", "LIVEPEER_ETH_KEYSTORE_PASSWORD": "password",
			"keystore_path": "/key", "eth_password": "/password", "LIVEPEER_ETH_ACCT_ADDR": "0xabc",
			"LIVEPEER_REMOTE_SIGNER_HEADERS": "Authorization: secret", "remote_signer_headers": "Authorization: secret",
			"LIVEPEER_REMOTE_SIGNER_WEBHOOK_URL": "https://auth.example", "remote_signer_webhook_url": "https://auth.example",
			"LIVEPEER_REMOTE_SIGNER_WEBHOOK_HEADERS": "X-Key: secret", "remote_signer_webhook_headers": "X-Key: secret",
			"remote_signer_allow_no_auth": "true",
		}
		restrictClusterAccessSecrets(service, env)
		for _, key := range []string{
			"LIVEPEER_ETH_KEYSTORE_B64", "LIVEPEER_ETH_KEYSTORE_PASSWORD", "keystore_path", "eth_password",
			"LIVEPEER_REMOTE_SIGNER_HEADERS", "remote_signer_headers", "LIVEPEER_REMOTE_SIGNER_WEBHOOK_URL", "remote_signer_webhook_url",
			"LIVEPEER_REMOTE_SIGNER_WEBHOOK_HEADERS", "remote_signer_webhook_headers", "remote_signer_allow_no_auth",
		} {
			if _, ok := env[key]; ok {
				t.Fatalf("%s retained %s", service, key)
			}
		}
		if env["LIVEPEER_ETH_ACCT_ADDR"] != "0xabc" {
			t.Fatalf("%s lost public wallet address", service)
		}
	}
	for _, service := range []string{"livepeer-gateway", "livepeer-signer"} {
		env := map[string]string{"LIVEPEER_ETH_KEYSTORE_B64": "key", "LIVEPEER_ETH_KEYSTORE_PASSWORD": "password"}
		restrictClusterAccessSecrets(service, env)
		if env["LIVEPEER_ETH_KEYSTORE_B64"] == "" || env["LIVEPEER_ETH_KEYSTORE_PASSWORD"] == "" {
			t.Fatalf("%s lost its local key material", service)
		}
	}
}

func writeTestEnvFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "service.env")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write env file: %v", err)
	}
	return path
}

// testLoadSharedEnv mimics the runProvision preload step so tests that
// previously relied on per-task env_file loading keep passing after the
// refactor that moved the load to the top of the provision run.
func testLoadSharedEnv(t *testing.T, m *inventory.Manifest) map[string]string {
	t.Helper()
	env, err := inventory.LoadSharedEnv(m, "", "")
	if err != nil {
		t.Fatalf("LoadSharedEnv: %v", err)
	}
	return env
}

// Job tokens are bound to the gateway's cell, so the auth webhook must reach
// that cell's Foghorn: never another cell's, and never the global alias.
func TestLivepeerGatewayAuthWebhookURLResolvesOwnCellFoghorn(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"fw-eu-1": {Cluster: "regional-eu"},
			"fw-us-1": {Cluster: "regional-us"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Hosts: []string{"fw-eu-1"}, Cluster: "media-eu"},
			"foghorn-us": {Enabled: true, Deploy: "foghorn", Hosts: []string{"fw-us-1"}, Cluster: "media-us"},
		},
	}
	got, _, err := livepeerGatewayAuthWebhookURLs(manifest, "media-us", "fw-eu-1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://fw-us-1.internal:18008/webhooks/livepeer/auth" {
		t.Fatalf("auth URL = %q, want the US cell Foghorn", got)
	}
	if _, _, err := livepeerGatewayAuthWebhookURLs(manifest, "media-ap", "fw-eu-1"); err == nil {
		t.Fatal("a gateway cluster without a Foghorn must not resolve an auth URL")
	}
}

func TestBuildServiceEnvVarsFailsProductionGatewayWithoutCellFoghorn(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"fw-ap-1": {Cluster: "media-ap"}},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway-ap": {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"fw-ap-1"}, Cluster: "media-ap"},
		},
	}
	_, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "livepeer-gateway-ap@fw-ap-1", Type: "livepeer-gateway", ServiceID: "livepeer-gateway-ap", Host: "fw-ap-1", ClusterID: "media-ap",
	}, manifest, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
	if err == nil || !strings.Contains(err.Error(), "auth webhook") {
		t.Fatalf("err = %v, want the unresolved auth webhook refusal", err)
	}
}

// A gateway, coordinator and Bridge provisioned from one manifest publish and
// read the same observation namespace: the manifest profile as environment and
// the gateway's own Livepeer network as chain ID.
func TestBuildServiceEnvVarsRendersStagingObservationNamespace(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "staging",
		Hosts: map[string]inventory.Host{
			"fw-stg-eu-1": {Cluster: "staging-media-eu"},
			"fw-stg-core": {Cluster: "staging-core"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Hosts: []string{"fw-stg-eu-1"}, Cluster: "staging-media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"fw-stg-eu-1"}, Cluster: "staging-media-eu", Config: map[string]string{
				"eth_acct_addr": "0x00000000000000000000000000000000000000aa", "keystore_path": "/var/lib/frameworks/livepeer-gateway/keystore/key.json",
			}},
			"network-observer": {Enabled: true, Hosts: []string{"fw-stg-core"}},
			"bridge":           {Enabled: true, Hosts: []string{"fw-stg-core"}},
		},
	}
	gateway, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "livepeer-gateway-eu@fw-stg-eu-1", Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: "fw-stg-eu-1", ClusterID: "staging-media-eu",
	}, manifest, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
	if err != nil {
		t.Fatalf("gateway env: %v", err)
	}
	if gateway["FRAMEWORKS_ENVIRONMENT"] != "staging" || gateway["FRAMEWORKS_NETWORK_ID"] != "42161" {
		t.Fatalf("gateway namespace = (%q, %q), want (staging, 42161)", gateway["FRAMEWORKS_ENVIRONMENT"], gateway["FRAMEWORKS_NETWORK_ID"])
	}
	for _, service := range []string{"network-observer", "bridge"} {
		env := map[string]string{}
		if err := applyNetworkObservationNamespace(manifest, service, env); err != nil {
			t.Fatalf("%s: %v", service, err)
		}
		if env["NETWORK_OBSERVER_ENVIRONMENT"] != "staging" {
			t.Fatalf("%s NETWORK_OBSERVER_ENVIRONMENT = %q, want staging", service, env["NETWORK_OBSERVER_ENVIRONMENT"])
		}
	}
}

func TestNetworkObservationNamespaceFollowsGatewayNetwork(t *testing.T) {
	for _, tc := range []struct {
		profile, network, wantEnv, wantNetwork string
	}{
		{"production", "arbitrum-one-mainnet", "production", "42161"},
		{"", "arbitrum-one-mainnet", "production", "42161"},
		{"dev", "offchain", "development", "0"},
		{"staging", "", "staging", "0"},
		{"staging", "arbitrum-sepolia", "staging", "421614"},
	} {
		env := map[string]string{"network": tc.network}
		if err := applyNetworkObservationNamespace(&inventory.Manifest{Profile: tc.profile}, "livepeer-gateway", env); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if env["FRAMEWORKS_ENVIRONMENT"] != tc.wantEnv || env["FRAMEWORKS_NETWORK_ID"] != tc.wantNetwork {
			t.Fatalf("%+v: got (%q, %q)", tc, env["FRAMEWORKS_ENVIRONMENT"], env["FRAMEWORKS_NETWORK_ID"])
		}
	}
	explicit := map[string]string{"network": "custom-chain", "FRAMEWORKS_NETWORK_ID": "31337", "FRAMEWORKS_ENVIRONMENT": "lab"}
	if err := applyNetworkObservationNamespace(&inventory.Manifest{Profile: "staging"}, "livepeer-gateway", explicit); err != nil {
		t.Fatalf("explicit namespace: %v", err)
	}
	if explicit["FRAMEWORKS_NETWORK_ID"] != "31337" || explicit["FRAMEWORKS_ENVIRONMENT"] != "lab" {
		t.Fatalf("explicit namespace overridden: %v", explicit)
	}
	if err := applyNetworkObservationNamespace(&inventory.Manifest{Profile: "staging"}, "livepeer-gateway", map[string]string{"network": "custom-chain"}); err == nil {
		t.Fatal("a network with no known chain ID must not publish under a guessed one")
	}
}

// renderGatewayAuthWebhook renders the livepeer-gateway-eu task on the given
// host and returns the auth webhook it was given.
func renderGatewayAuthWebhook(t *testing.T, manifest *inventory.Manifest, host string) string {
	t.Helper()
	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "livepeer-gateway-eu@" + host, Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: host, ClusterID: "media-eu",
	}, manifest, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
	if err != nil {
		t.Fatalf("render gateway on %s: %v", host, err)
	}
	return env["auth_webhook_url"]
}

// Each gateway's auth webhook is the Foghorn replica in its own failure
// domain: a gateway sharing a host with a replica of its cell's Foghorn uses
// that replica, so losing one Foghorn host stops only the gateway beside it.
func TestLivepeerGatewayAuthWebhookUsesColocatedFoghornReplica(t *testing.T) {
	hosts := []string{"fw-eu-1", "fw-eu-2", "fw-eu-3"}
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts:   map[string]inventory.Host{"fw-eu-1": {}, "fw-eu-2": {}, "fw-eu-3": {}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: hosts, Cluster: "media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: hosts, Cluster: "media-eu"},
		},
	}
	for _, host := range hosts {
		want := "http://" + host + ".internal:18008/webhooks/livepeer/auth"
		if got := renderGatewayAuthWebhook(t, manifest, host); got != want {
			t.Fatalf("gateway on %s: auth URL = %q, want its co-located Foghorn %q", host, got, want)
		}
	}
}

// Every other replica of the cell's Foghorn backs the chosen one, so a silent
// replica does not stop the gateway from authorizing new streams while another
// replica of the same cell answers. A single-replica cell has no fallbacks, and
// an operator's own auth_webhook_url gets none the CLI did not choose.
func TestLivepeerGatewayAuthWebhookFallsBackToTheCellsOtherReplicas(t *testing.T) {
	foghornHosts := []string{"fw-eu-1", "fw-eu-2", "fw-eu-3"}
	gatewayHosts := []string{"fw-eu-1", "fw-eu-2", "fw-eu-3", "gw-eu-1", "gw-eu-2"}
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts:   map[string]inventory.Host{"fw-eu-1": {}, "fw-eu-2": {}, "fw-eu-3": {}, "gw-eu-1": {}, "gw-eu-2": {}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: foghornHosts, Cluster: "media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: gatewayHosts, Cluster: "media-eu"},
		},
	}
	urlOf := func(host string) string { return "http://" + host + ".internal:18008/webhooks/livepeer/auth" }
	render := func(host string) map[string]string {
		t.Helper()
		env, err := buildServiceEnvVars(&orchestrator.Task{
			Name: "livepeer-gateway-eu@" + host, Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: host, ClusterID: "media-eu",
		}, manifest, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
		if err != nil {
			t.Fatalf("render gateway on %s: %v", host, err)
		}
		return env
	}
	for _, host := range gatewayHosts {
		env := render(host)
		var all []string
		all = append(all, env["auth_webhook_url"])
		all = append(all, strings.Split(env["auth_webhook_fallback_urls"], ",")...)
		var want []string
		for _, h := range foghornHosts {
			want = append(want, urlOf(h))
		}
		got := slices.Clone(all)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("gateway on %s: auth URL %q with fallbacks %q, want every replica of the cell exactly once",
				host, env["auth_webhook_url"], env["auth_webhook_fallback_urls"])
		}
		if again := render(host); again["auth_webhook_fallback_urls"] != env["auth_webhook_fallback_urls"] {
			t.Fatalf("gateway on %s: fallbacks changed between renders: %q then %q", host, env["auth_webhook_fallback_urls"], again["auth_webhook_fallback_urls"])
		}
	}

	single := &inventory.Manifest{
		Profile: "dev",
		Hosts:   map[string]inventory.Host{"fw-eu-1": {}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: []string{"fw-eu-1"}, Cluster: "media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: []string{"fw-eu-1"}, Cluster: "media-eu"},
		},
	}
	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "livepeer-gateway-eu@fw-eu-1", Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: "fw-eu-1", ClusterID: "media-eu",
	}, single, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
	if err != nil {
		t.Fatal(err)
	}
	if got := env["auth_webhook_fallback_urls"]; got != "" {
		t.Fatalf("single-replica cell: fallbacks = %q, want none", got)
	}

	explicit := *manifest
	explicit.Services = maps.Clone(manifest.Services)
	gw := explicit.Services["livepeer-gateway-eu"]
	gw.Config = map[string]string{"auth_webhook_url": "https://auth.example/webhooks/livepeer/auth"}
	explicit.Services["livepeer-gateway-eu"] = gw
	env, err = buildServiceEnvVars(&orchestrator.Task{
		Name: "livepeer-gateway-eu@gw-eu-1", Type: "livepeer-gateway", ServiceID: "livepeer-gateway-eu", Host: "gw-eu-1", ClusterID: "media-eu",
	}, &explicit, gatewayRuntimeData(), "", "", map[string]string{}, nil, "native")
	if err != nil {
		t.Fatal(err)
	}
	if env["auth_webhook_url"] != "https://auth.example/webhooks/livepeer/auth" || env["auth_webhook_fallback_urls"] != "" {
		t.Fatalf("explicit auth webhook: got %q with fallbacks %q, want it alone", env["auth_webhook_url"], env["auth_webhook_fallback_urls"])
	}
}

// A gateway on a host without a Foghorn replica gets one replica of its
// cell's Foghorn, chosen from its own host name, so the same render always
// yields the same replica and gateways on different hosts spread across the
// replicas instead of all depending on the first one.
func TestLivepeerGatewayAuthWebhookSpreadsRemoteGatewaysAcrossReplicas(t *testing.T) {
	foghornHosts := []string{"fw-eu-1", "fw-eu-2", "fw-eu-3"}
	gatewayHosts := []string{"gw-eu-1", "gw-eu-2", "gw-eu-3", "gw-eu-4", "gw-eu-5", "gw-eu-6"}
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts:   map[string]inventory.Host{},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":          {Enabled: true, Deploy: "foghorn", Hosts: foghornHosts, Cluster: "media-eu"},
			"livepeer-gateway-eu": {Enabled: true, Deploy: "livepeer-gateway", Hosts: gatewayHosts, Cluster: "media-eu"},
		},
	}
	for _, h := range append(slices.Clone(foghornHosts), gatewayHosts...) {
		manifest.Hosts[h] = inventory.Host{}
	}
	valid := map[string]bool{}
	for _, h := range foghornHosts {
		valid["http://"+h+".internal:18008/webhooks/livepeer/auth"] = true
	}
	used := map[string]bool{}
	for _, host := range gatewayHosts {
		got := renderGatewayAuthWebhook(t, manifest, host)
		if !valid[got] {
			t.Fatalf("gateway on %s: auth URL = %q, want one of the cell's Foghorn replicas", host, got)
		}
		if again := renderGatewayAuthWebhook(t, manifest, host); again != got {
			t.Fatalf("gateway on %s: auth URL changed between renders: %q then %q", host, got, again)
		}
		used[got] = true
	}
	if len(used) < 2 {
		t.Fatalf("gateways on %d hosts all use %v; they must spread across the Foghorn replicas", len(gatewayHosts), used)
	}
}
