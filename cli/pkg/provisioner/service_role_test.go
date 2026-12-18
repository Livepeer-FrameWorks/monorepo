package provisioner

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"frameworks/cli/pkg/inventory"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
)

func TestServiceVarsBuilderCleanupOnlySkipsInstallInputs(t *testing.T) {
	builder := serviceVarsBuilderFor(ServiceRoleConfig{
		ServiceName: "livepeer-gateway",
		StateDirs:   []string{"/var/lib/frameworks/livepeer-gateway"},
	})

	vars, err := builder(context.Background(), inventory.Host{Name: "regional-eu-1"}, ServiceConfig{
		Mode: "native",
		EnvVars: map[string]string{
			"LIVEPEER_ETH_KEYSTORE_B64": "not-base64",
		},
		Metadata: map[string]any{"_cleanup_only": true},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("cleanup-only native vars returned error: %v", err)
	}
	if !reflect.DeepEqual(vars, map[string]any{"go_service_name": "livepeer-gateway"}) {
		t.Fatalf("cleanup-only native vars = %#v", vars)
	}
}

func TestServiceVarsBuilderCleanupOnlyComposeVars(t *testing.T) {
	builder := serviceVarsBuilderFor(ServiceRoleConfig{ServiceName: "metabase"})

	vars, err := builder(context.Background(), inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{"_cleanup_only": true},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("cleanup-only docker vars returned error: %v", err)
	}
	want := map[string]any{
		"compose_stack_name":        "metabase",
		"compose_stack_project_dir": "/opt/frameworks/metabase",
	}
	if !reflect.DeepEqual(vars, want) {
		t.Fatalf("cleanup-only docker vars = %#v, want %#v", vars, want)
	}
}

func TestServiceComposeVarsUsesSeparateContainerPortAndHealthPath(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:   "metabase",
		DefaultPort:   3001,
		ContainerPort: 3000,
		HealthPath:    "/api/health",
		DefaultImage:  "metabase/metabase:v0.59.1",
	}, inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.5"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	if got := vars["compose_stack_wait"]; got != false {
		t.Fatalf("compose_stack_wait got %v, want false", got)
	}
	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service got %T, want map[string]any", vars["compose_stack_service"])
	}
	if got := service["port"]; got != 3001 {
		t.Fatalf("port got %v, want 3001", got)
	}
	if got := service["container_port"]; got != 3000 {
		t.Fatalf("container_port got %v, want 3000", got)
	}
	if got := service["health_path"]; got != "/api/health" {
		t.Fatalf("health_path got %v, want /api/health", got)
	}
}

// The compose rollout gate (compose_stack validate.yml waits on health_path
// until 200) must probe Chandler's READINESS endpoint, not its liveness one.
// Chandler's /health is up before its immutable S3 backend is proven reachable,
// so gating rollout on /health would deploy an instance that returns 503 for
// every asset. This pins the chain: servicedefs declares /ready, and the compose vars
// propagate it to the gate. Paired with the /ready-returns-503-on-unreachable-store
// handler test, an unreachable store therefore fails rollout.
func TestChandlerComposeRolloutGateProbesReadiness(t *testing.T) {
	def, ok := servicedefs.Lookup("chandler")
	if !ok {
		t.Fatal("servicedefs.Lookup(chandler) not found")
	}
	if def.ReadinessPath() != "/ready" {
		t.Fatalf("chandler ReadinessPath = %q, want /ready", def.ReadinessPath())
	}
	if def.HealthPath != "/health" {
		t.Fatalf("chandler HealthPath (liveness) = %q, want /health", def.HealthPath)
	}

	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "chandler",
		DefaultPort:  def.DefaultPort,
		DefaultImage: "ghcr.io/livepeer-frameworks/chandler:test",
		HealthPath:   def.ReadinessPath(),
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}
	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service got %T, want map[string]any", vars["compose_stack_service"])
	}
	if got := service["health_path"]; got != "/ready" {
		t.Fatalf("chandler rollout-gate health_path = %v, want /ready", got)
	}
}

// Production Chandler deploys in native (go_service) mode, so the NATIVE rollout gate must probe readiness — not just
// the listener. serviceNativeVars must surface Chandler's /ready path + http protocol so go_service validate.yml GETs
// it (200 required) and a store-unreachable Chandler fails rollout instead of reporting healthy. BinaryURL
// short-circuits artifact resolution (no network).
func TestServiceNativeVarsWiresReadinessProbe(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "chandler",
		DefaultPort: 18020,
		HealthPath:  servicedefs.Services["chandler"].ReadinessPath(), // /ready
	}, inventory.Host{Name: "media-eu-1"}, ServiceConfig{
		Mode:      "native",
		BinaryURL: "http://example.invalid/chandler.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}
	if got := vars["go_service_health_path"]; got != "/ready" {
		t.Fatalf("go_service_health_path = %v, want /ready", got)
	}
	if got := vars["go_service_health_protocol"]; got != "http" {
		t.Fatalf("go_service_health_protocol = %v, want http", got)
	}
}

// The readiness path is AUTHORITATIVE: request metadata must NOT be able to override it. A stale/accidental
// `health_path: /health` must not downgrade Chandler's store-backed /ready gate to plain liveness (which would let a
// broken Chandler deploy green). The native readiness var stays /ready regardless of the metadata value.
func TestServiceNativeVarsReadinessPathNotMetadataOverridable(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "chandler",
		DefaultPort: 18020,
		HealthPath:  servicedefs.Services["chandler"].ReadinessPath(), // /ready
	}, inventory.Host{Name: "media-eu-1"}, ServiceConfig{
		Mode:      "native",
		BinaryURL: "http://example.invalid/chandler.tar.gz",
		Metadata:  map[string]any{"health_path": "/health"}, // attempted downgrade — must be ignored
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}
	if got := vars["go_service_health_path"]; got != "/ready" {
		t.Fatalf("readiness path = %v, want /ready (metadata must not downgrade it)", got)
	}
}

// A gRPC-readiness native service (decklog) declares no HTTP readiness, so the native gate falls back to the TCP
// listener check: health_protocol is non-http, and validate.yml gates the wait_for on that. This keeps the TCP
// fallback for services without an HTTP readiness endpoint.
func TestServiceNativeVarsNonHTTPReadinessFallsBackToPort(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "decklog",
		DefaultPort: 18006,
		HealthPath:  servicedefs.Services["decklog"].ReadinessPath(),
	}, inventory.Host{Name: "data-eu-1"}, ServiceConfig{
		Mode:      "native",
		BinaryURL: "http://example.invalid/decklog.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}
	if got := vars["go_service_health_protocol"]; got == "http" {
		t.Fatalf("decklog health_protocol = %v, want non-http (grpc) so validate.yml uses the TCP fallback", got)
	}
}

func TestServiceComposeVarsMapsMetabasePostgresEnv(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:   "metabase",
		DefaultPort:   3001,
		ContainerPort: 3000,
		HealthPath:    "/api/health",
		DefaultImage:  "metabase/metabase:v0.59.1",
	}, inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.5"}, ServiceConfig{
		Mode: "docker",
		EnvVars: map[string]string{
			"DATABASE_HOST":     "127.0.0.1",
			"DATABASE_PORT":     "5432",
			"DATABASE_NAME":     "metabase",
			"DATABASE_USER":     "metabase",
			"DATABASE_PASSWORD": "metabase-secret",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	env, ok := vars["compose_stack_env"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_env got %T, want map[string]any", vars["compose_stack_env"])
	}
	for key, want := range map[string]any{
		"MB_DB_TYPE":   "postgres",
		"MB_DB_HOST":   "10.88.0.5",
		"MB_DB_PORT":   "5432",
		"MB_DB_DBNAME": "metabase",
		"MB_DB_USER":   "metabase",
		"MB_DB_PASS":   "metabase-secret",
	} {
		if got := env[key]; got != want {
			t.Fatalf("%s got %v, want %v", key, got, want)
		}
	}
	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service got %T, want map[string]any", vars["compose_stack_service"])
	}
	assertStringSlice(t, service["volumes"], []string{"/var/lib/frameworks/metabase:/metabase-data", "./metabase/log4j2.xml:/etc/metabase/log4j2.xml:ro"})
	assertStringSlice(t, service["extra_hosts"], []string{})
	wantStateDirs := []map[string]string{{
		"path":  "/var/lib/frameworks/metabase",
		"owner": "2000",
		"group": "2000",
		"mode":  "0750",
	}}
	if got := vars["compose_stack_state_dirs"]; !reflect.DeepEqual(got, wantStateDirs) {
		t.Fatalf("compose_stack_state_dirs got %#v, want %#v", got, wantStateDirs)
	}
}

func TestServiceComposeVarsRunsMetabaseLoggersAtInfo(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "metabase",
		DefaultPort:  3001,
		DefaultImage: "metabase/metabase:v0.59.1",
	}, inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.5"}, ServiceConfig{
		Mode:     "docker",
		EnvVars:  map[string]string{"JAVA_OPTS": "-Xmx2g"},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}
	env := vars["compose_stack_env"].(map[string]any)
	if got, want := env["JAVA_OPTS"], "-Xmx2g -Dlog4j.configurationFile=file:/etc/metabase/log4j2.xml"; got != want {
		t.Fatalf("JAVA_OPTS = %v, want %v", got, want)
	}
	files := decodedComposeFiles(t, vars)
	config := files["metabase/log4j2.xml"]
	if config == "" {
		t.Fatalf("compose_stack_files has no metabase/log4j2.xml: %#v", files)
	}
	if strings.Contains(config, `level="DEBUG"`) || strings.Contains(config, `level="TRACE"`) {
		t.Fatalf("metabase log4j2.xml enables debug logging:\n%s", config)
	}
	for _, logger := range []string{`name="metabase" level="INFO"`, `name="metabase-enterprise" level="INFO"`} {
		if !strings.Contains(config, logger) {
			t.Fatalf("metabase log4j2.xml missing %s:\n%s", logger, config)
		}
	}
}

func TestServiceComposeVarsPersistsGrafanaState(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:   "grafana",
		DefaultPort:   3000,
		ContainerPort: 3000,
		HealthPath:    "/api/health",
		DefaultImage:  "grafana/grafana:13.0.1",
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service got %T, want map[string]any", vars["compose_stack_service"])
	}
	assertStringSlice(t, service["volumes"], []string{"/var/lib/frameworks/grafana:/var/lib/grafana"})
	wantStateDirs := []map[string]string{{
		"path":  "/var/lib/frameworks/grafana",
		"owner": "472",
		"group": "0",
		"mode":  "0750",
	}}
	if got := vars["compose_stack_state_dirs"]; !reflect.DeepEqual(got, wantStateDirs) {
		t.Fatalf("compose_stack_state_dirs got %#v, want %#v", got, wantStateDirs)
	}
}

func TestServiceComposeVarsPassesRegistryAuthForGHCRImages(t *testing.T) {
	clearRegistryAuthEnv(t)

	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "chartroom",
		DefaultPort:  18030,
		DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-chartroom:latest",
	}, inventory.Host{Name: "regional-us-1"}, ServiceConfig{
		Mode: "docker",
		EnvVars: map[string]string{
			"GITHUB_ACTOR": "frameworks-bot",
			"GHCR_TOKEN":   "secret",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	auth, ok := vars["compose_stack_registry_auth"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_registry_auth got %T, want map[string]any", vars["compose_stack_registry_auth"])
	}
	if got := auth["registry_url"]; got != "ghcr.io" {
		t.Fatalf("registry_url got %v, want ghcr.io", got)
	}
	if got := auth["username"]; got != "frameworks-bot" {
		t.Fatalf("username got %v, want frameworks-bot", got)
	}
	if got := auth["password"]; got != "secret" {
		t.Fatalf("password got %v, want secret", got)
	}
	if got := vars["compose_stack_require_registry_auth"]; got != true {
		t.Fatalf("compose_stack_require_registry_auth got %v, want true", got)
	}
}

func TestServiceComposeVarsOmitsIncompleteRegistryAuth(t *testing.T) {
	clearRegistryAuthEnv(t)

	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "chartroom",
		DefaultPort:  18030,
		DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-chartroom:latest",
	}, inventory.Host{Name: "regional-us-1"}, ServiceConfig{
		Mode: "docker",
		EnvVars: map[string]string{
			"GHCR_TOKEN": "secret",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	auth, ok := vars["compose_stack_registry_auth"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_registry_auth got %T, want map[string]any", vars["compose_stack_registry_auth"])
	}
	if len(auth) != 0 {
		t.Fatalf("compose_stack_registry_auth got %v, want empty", auth)
	}
	if got := vars["compose_stack_require_registry_auth"]; got != true {
		t.Fatalf("compose_stack_require_registry_auth got %v, want true", got)
	}
}

func TestServiceComposeVarsInstallsDataMigrationsMarkerFromMetadata(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "purser",
		DefaultPort:  18003,
		DefaultImage: "example/purser:test",
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{"data_migrations": true},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	if got := vars["compose_stack_data_migrations_marker"]; got != datamigrate.AdoptionMarkerPath("purser") {
		t.Fatalf("compose_stack_data_migrations_marker got %v", got)
	}
}

func TestServiceComposeVarsInstallsDataMigrationsMarkerAtDeployName(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "purser",
		DefaultPort:  18003,
		DefaultImage: "example/purser:test",
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:       "docker",
		DeployName: "billing-api",
		Metadata:   map[string]any{"data_migrations": true},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	if got := vars["compose_stack_data_migrations_marker"]; got != datamigrate.AdoptionMarkerPath("billing-api") {
		t.Fatalf("compose_stack_data_migrations_marker got %v", got)
	}
}

func TestServiceComposeVarsInstallsSkipperSources(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "skipper",
		DefaultPort:  18018,
		DefaultImage: "example/skipper:test",
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:     "docker",
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	files, ok := vars["compose_stack_files"].(map[string]string)
	if !ok {
		t.Fatalf("compose_stack_files got %T, want map[string]string", vars["compose_stack_files"])
	}
	if _, present := files["skipper/sitemaps/frameworks.txt"]; !present {
		t.Fatalf("expected frameworks sitemap source file, got keys %v", reflect.ValueOf(files).MapKeys())
	}
	if _, present := files["skipper/faq/protocol-selection.md"]; !present {
		t.Fatalf("expected local FAQ source file, got keys %v", reflect.ValueOf(files).MapKeys())
	}

	service, ok := vars["compose_stack_service"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service got %T, want map[string]any", vars["compose_stack_service"])
	}
	assertStringSlice(t, service["volumes"], []string{"./skipper:/etc/skipper:ro"})
	env, ok := vars["compose_stack_env"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_env got %T, want map[string]any", vars["compose_stack_env"])
	}
	if got := env["SKIPPER_SITEMAPS_DIR"]; got != "/etc/skipper/sitemaps" {
		t.Fatalf("SKIPPER_SITEMAPS_DIR = %v, want /etc/skipper/sitemaps", got)
	}
}

func TestServiceComposeVarsAcceptsCommonGHCRPATNames(t *testing.T) {
	clearRegistryAuthEnv(t)

	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
		ServiceName:  "chartroom",
		DefaultPort:  18030,
		DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-chartroom:latest",
	}, inventory.Host{Name: "regional-us-1"}, ServiceConfig{
		Mode: "docker",
		EnvVars: map[string]string{
			"GITHUB_USER": "frameworks-bot",
			"CR_PAT":      "secret",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}

	auth, ok := vars["compose_stack_registry_auth"].(map[string]any)
	if !ok {
		t.Fatalf("compose_stack_registry_auth got %T, want map[string]any", vars["compose_stack_registry_auth"])
	}
	if got := auth["registry_url"]; got != "ghcr.io" {
		t.Fatalf("registry_url got %v, want ghcr.io", got)
	}
	if got := auth["username"]; got != "frameworks-bot" {
		t.Fatalf("username got %v, want frameworks-bot", got)
	}
	if got := auth["password"]; got != "secret" {
		t.Fatalf("password got %v, want secret", got)
	}
}

func clearRegistryAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"DOCKER_REGISTRY",
		"CONTAINER_REGISTRY",
		"REGISTRY_URL",
		"REGISTRY_HOST",
		"DOCKER_USERNAME",
		"DOCKER_USER",
		"REGISTRY_USERNAME",
		"REGISTRY_USER",
		"GHCR_USERNAME",
		"GHCR_USER",
		"GHCR_OWNER",
		"GITHUB_ACTOR",
		"GITHUB_USERNAME",
		"GITHUB_USER",
		"DOCKER_PASSWORD",
		"DOCKER_TOKEN",
		"REGISTRY_PASSWORD",
		"REGISTRY_TOKEN",
		"GHCR_TOKEN",
		"GHCR_PAT",
		"CR_PAT",
		"GITHUB_TOKEN",
		"GITHUB_PAT",
		"GITHUB_PACKAGES_TOKEN",
		"PACKAGE_REGISTRY_TOKEN",
		"CONTAINER_REGISTRY_TOKEN",
		"REGISTRY_PAT",
	} {
		t.Setenv(key, "")
	}
}

func TestServiceNativeVarsIncludesRuntimePackages(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName:           "livepeer-gateway",
		DefaultPort:           8935,
		RuntimePackages:       []string{"common-runtime"},
		DebianRuntimePackages: []string{"libva-drm2"},
		PacmanRuntimePackages: []string{"libva"},
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:      "native",
		Version:   "vtest",
		BinaryURL: "https://example.test/livepeer.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}

	assertStringSlice(t, vars["go_service_runtime_packages"], []string{"common-runtime"})
	assertStringSlice(t, vars["go_service_debian_runtime_packages"], []string{"libva-drm2"})
	assertStringSlice(t, vars["go_service_pacman_runtime_packages"], []string{"libva"})
}

func TestServiceNativeVarsDefaultsRuntimePackagesToEmptyLists(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "quartermaster",
		DefaultPort: 18002,
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:      "native",
		Version:   "vtest",
		BinaryURL: "https://example.test/quartermaster.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}

	assertStringSlice(t, vars["go_service_runtime_packages"], []string{})
	assertStringSlice(t, vars["go_service_debian_runtime_packages"], []string{})
	assertStringSlice(t, vars["go_service_pacman_runtime_packages"], []string{})
}

func TestServiceNativeVarsBuildsLivepeerGatewayArgsAndStateDir(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "livepeer-gateway",
		DefaultPort: 8935,
		StateDirs:   []string{"/var/lib/frameworks/livepeer-gateway", "/var/lib/frameworks/livepeer-gateway/keystore"},
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:      "native",
		Version:   "vtest",
		BinaryURL: "https://example.test/livepeer.tar.gz",
		EnvVars: map[string]string{
			"network":                       "arbitrum-one-mainnet",
			"http_addr":                     "127.0.0.1:8935",
			"http_ingest":                   "true",
			"cli_addr":                      "127.0.0.1:7935",
			"trusted_proxy_cidrs":           "127.0.0.1/32,::1/128",
			"enable_cli_tx_routes":          "true",
			"max_total_ev":                  "9000000000000",
			"rtmp_addr":                     "",
			"auth_webhook_url":              "http://foghorn.internal:18008/webhooks/livepeer/auth",
			"gateway_host":                  "livepeer.media.example",
			"max_sessions":                  "500",
			"max_price_per_unit":            "1200",
			"pixels_per_unit":               "1",
			"max_ticket_ev":                 "3000000000000",
			"deposit_multiplier":            "1",
			"block_polling_interval":        "20",
			"monitor":                       "true",
			"remote_signer_url":             "http://127.0.0.1:18016",
			"remote_signer_headers":         "Authorization: Bearer test",
			"remote_signer_webhook_url":     "https://auth.example",
			"remote_signer_webhook_headers": "X-Test: yes",
			"remote_signer_allow_no_auth":   "false",
			"eth_url":                       "https://arb.example",
			"eth_acct_addr":                 "0xabc123",
			"orch_webhook_url":              "https://orch.example",
			"remote_discovery":              "true",
			"keystore_path":                 "/etc/frameworks/livepeer-keystore",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}

	assertStringSlice(t, vars["go_service_state_dirs"], []string{"/var/lib/frameworks/livepeer-gateway", "/var/lib/frameworks/livepeer-gateway/keystore"})
	env, ok := vars["go_service_env"].(map[string]any)
	if !ok {
		t.Fatalf("go_service_env got %T, want map[string]any", vars["go_service_env"])
	}
	if got := env["LP_DATADIR"]; got != "/var/lib/frameworks/livepeer-gateway" {
		t.Fatalf("LP_DATADIR got %v", got)
	}
	if got := env["HOME"]; got != "/var/lib/frameworks/livepeer-gateway" {
		t.Fatalf("HOME got %v", got)
	}
	if got := vars["go_service_validate_timeout"]; got != 300 {
		t.Fatalf("go_service_validate_timeout got %v, want 300", got)
	}
	assertStringSlice(t, vars["go_service_args"], []string{
		"-gateway",
		"-dataDir=/var/lib/frameworks/livepeer-gateway",
		"-network=arbitrum-one-mainnet",
		"-httpAddr=127.0.0.1:8935",
		"-httpIngest=true",
		"-cliAddr=127.0.0.1:7935",
		"-trustedProxyCIDRs=127.0.0.1/32,::1/128",
		"-rtmpAddr=",
		"-enableCliTxRoutes=true",
		"-maxTotalEV=9000000000000",
		"-remoteSignerAllowNoAuth=false",
		"-gatewayHost=livepeer.media.example",
		"-maxSessions=500",
		"-maxPricePerUnit=1200",
		"-pixelsPerUnit=1",
		"-maxTicketEV=3000000000000",
		"-depositMultiplier=1",
		"-blockPollingInterval=20",
		"-monitor=true",
		"-ethAcctAddr=0xabc123",
		"-remoteDiscovery=true",
		"-ethKeystorePath=/etc/frameworks/livepeer-keystore",
	})
	for key, want := range map[string]string{
		"LP_ETHURL":                     "https://arb.example",
		"LP_REMOTESIGNERURL":            "http://127.0.0.1:18016",
		"LP_REMOTESIGNERHEADERS":        "Authorization: Bearer test",
		"LP_REMOTESIGNERWEBHOOKURL":     "https://auth.example",
		"LP_REMOTESIGNERWEBHOOKHEADERS": "X-Test: yes",
		"LP_AUTHWEBHOOKURL":             "http://foghorn.internal:18008/webhooks/livepeer/auth",
		"LP_ORCHWEBHOOKURL":             "https://orch.example",
	} {
		if got := env[key]; got != want {
			t.Fatalf("env %s = %v, want %q", key, got, want)
		}
	}
	if got := vars["go_service_sandbox"]; got != true {
		t.Fatalf("go_service_sandbox got %v, want true", got)
	}
}

// go-livepeer reads every flag from LP_<FLAG NAME UPPERCASED> (ff.WithEnvVarPrefix("LP")),
// so credentials travel in the 0600 env file instead of the world-readable
// unit file and the process command line.
func TestLivepeerNativeSecretsStayOutOfExecStart(t *testing.T) {
	secrets := map[string]string{
		"eth_url":                       "https://arb-mainnet.example/v2/rpc-api-key-111",
		"eth_password":                  "keystore-password-222",
		"remote_signer_url":             "https://signer:signer-pass-333@signer.example",
		"remote_signer_headers":         "Authorization:Bearer signer-token-444",
		"remote_signer_webhook_url":     "https://hook.example/auth?token=hook-token-555",
		"remote_signer_webhook_headers": "Authorization:Bearer hook-token-666",
		"auth_webhook_url":              "https://foghorn.example/webhooks/livepeer/auth?key=auth-key-777",
		"auth_webhook_fallback_urls":    "https://foghorn-2.example/webhooks/livepeer/auth?key=auth-key-999",
		"orch_webhook_url":              "https://orch.example/discover?key=orch-key-888",
	}
	for _, serviceName := range []string{"livepeer-gateway", "livepeer-signer"} {
		envVars := map[string]string{"network": "arbitrum-one-mainnet", "http_addr": "127.0.0.1:8935"}
		maps.Copy(envVars, secrets)
		stateDirs := []string{"/var/lib/frameworks/" + serviceName, "/var/lib/frameworks/" + serviceName + "/keystore"}
		vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
			ServiceName: serviceName, DefaultPort: 8935, StateDirs: stateDirs,
		}, inventory.Host{Name: "media-1"}, ServiceConfig{
			Mode: "native", BinaryURL: "https://example.test/livepeer.tar.gz", EnvVars: envVars, Metadata: map[string]any{},
		}, RoleBuildHelpers{})
		if err != nil {
			t.Fatalf("%s vars: %v", serviceName, err)
		}
		args := stringSliceFromAny(vars["go_service_args"])
		unit := renderGoServiceUnit(serviceName, args, false, true, stateDirs)
		envFile := renderGoServiceEnvFile(stringMapFromAny(vars["go_service_env"]))
		for key, secret := range secrets {
			if strings.Contains(unit, secret) || strings.Contains(strings.Join(args, " "), secret) {
				t.Fatalf("%s: %s value leaked into ExecStart:\n%s", serviceName, key, unit)
			}
			if !strings.Contains(envFile, secret) {
				t.Fatalf("%s: env file does not carry %s:\n%s", serviceName, key, envFile)
			}
		}
		for _, envKey := range []string{"LP_ETHURL=", "LP_ETHPASSWORD=", "LP_REMOTESIGNERURL=", "LP_REMOTESIGNERHEADERS=", "LP_REMOTESIGNERWEBHOOKURL=", "LP_REMOTESIGNERWEBHOOKHEADERS=", "LP_AUTHWEBHOOKURL=", "LP_AUTHWEBHOOKFALLBACKURLS=", "LP_ORCHWEBHOOKURL="} {
			if !strings.Contains(envFile, "\n"+envKey) && !strings.HasPrefix(envFile, envKey) {
				t.Fatalf("%s: env file missing %s:\n%s", serviceName, envKey, envFile)
			}
		}
		if !slices.Contains(args, "-network=arbitrum-one-mainnet") || !slices.Contains(args, "-httpAddr=127.0.0.1:8935") {
			t.Fatalf("%s: non-secret flags must stay in argv: %v", serviceName, args)
		}
	}
}

// A rotated credential changes only the env file, which the fingerprint
// covers, so provisioning restarts the gateway with the new value.
func TestLivepeerSecretRotationChangesEnvFingerprint(t *testing.T) {
	render := func(ethURL string) (string, string) {
		vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
			ServiceName: "livepeer-gateway", DefaultPort: 8935,
			StateDirs: []string{"/var/lib/frameworks/livepeer-gateway"},
		}, inventory.Host{Name: "media-1"}, ServiceConfig{
			Mode: "native", BinaryURL: "https://example.test/livepeer.tar.gz",
			EnvVars: map[string]string{"eth_url": ethURL}, Metadata: map[string]any{},
		}, RoleBuildHelpers{})
		if err != nil {
			t.Fatal(err)
		}
		env := sha256Hex(renderGoServiceEnvFile(stringMapFromAny(vars["go_service_env"])))
		unit := sha256Hex(renderGoServiceUnit("livepeer-gateway", stringSliceFromAny(vars["go_service_args"]), false, true, nil))
		return env, unit
	}
	envA, unitA := render("https://arb.example/key-a")
	envB, unitB := render("https://arb.example/key-b")
	if envA == envB {
		t.Fatal("rotating eth_url must change the env file fingerprint")
	}
	if unitA != unitB {
		t.Fatal("rotating eth_url must not change the unit file")
	}
}

// The fingerprint hashes renderGoServiceUnit against the unit go_service
// renders on the host, so every literal line of service.j2 must appear in it.
// The sandboxed gateway and the memory-capped bridge between them reach every
// conditional block.
func TestRenderGoServiceUnitCoversTemplateLiterals(t *testing.T) {
	template := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/go_service/templates/service.j2")
	unit := renderGoServiceUnit("livepeer-gateway", []string{"-gateway"}, true, true, []string{"/var/lib/frameworks/livepeer-gateway"})
	capped := renderGoServiceUnit("bridge", nil, true, false, nil)
	for _, line := range strings.Split(template, "\n") {
		if line == "" || strings.Contains(line, "{{") || strings.Contains(line, "{%") {
			continue
		}
		if !strings.Contains(unit, line+"\n") && !strings.Contains(capped, line+"\n") {
			t.Fatalf("renderGoServiceUnit is missing template line %q:\n%s\n%s", line, unit, capped)
		}
	}
	if !strings.HasSuffix(unit, "\n[Install]\nWantedBy=multi-user.target\n") {
		t.Fatalf("unexpected unit tail:\n%s", unit)
	}
}

func TestServiceNativeVarsMaterializesLivepeerKeystoreFiles(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "livepeer-gateway",
		DefaultPort: 8935,
		StateDirs:   []string{"/var/lib/frameworks/livepeer-gateway", "/var/lib/frameworks/livepeer-gateway/keystore"},
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:      "native",
		Version:   "vtest",
		BinaryURL: "https://example.test/livepeer.tar.gz",
		EnvVars: map[string]string{
			"LIVEPEER_ETH_KEYSTORE_B64":      "eyJhZGRyZXNzIjoiMHhhYmMifQo=",
			"LIVEPEER_ETH_KEYSTORE_PASSWORD": "secret-password",
		},
		Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}

	assertStringSlice(t, vars["go_service_args"], []string{
		"-gateway",
		"-dataDir=/var/lib/frameworks/livepeer-gateway",
		"-ethKeystorePath=/var/lib/frameworks/livepeer-gateway/keystore/key.json",
	})

	files, ok := vars["go_service_files"].([]map[string]string)
	if !ok {
		t.Fatalf("go_service_files got %T, want []map[string]string", vars["go_service_files"])
	}
	if len(files) != 2 {
		t.Fatalf("go_service_files got %v, want 2 files", files)
	}
	if files[0]["path"] != "/var/lib/frameworks/livepeer-gateway/keystore/key.json" {
		t.Fatalf("unexpected keystore path: %v", files[0])
	}
	if files[0]["content"] != "{\"address\":\"0xabc\"}\n" {
		t.Fatalf("unexpected keystore content: %q", files[0]["content"])
	}
	if files[1]["path"] != "/var/lib/frameworks/livepeer-gateway/eth-password" {
		t.Fatalf("unexpected password path: %v", files[1])
	}
	if files[1]["content"] != "secret-password" {
		t.Fatalf("unexpected password content: %q", files[1]["content"])
	}
	env, ok := vars["go_service_env"].(map[string]any)
	if !ok {
		t.Fatalf("go_service_env got %T, want map[string]any", vars["go_service_env"])
	}
	if _, ok := env["LIVEPEER_ETH_KEYSTORE_B64"]; ok {
		t.Fatal("LIVEPEER_ETH_KEYSTORE_B64 should not remain in service env")
	}
	if _, ok := env["LIVEPEER_ETH_KEYSTORE_PASSWORD"]; ok {
		t.Fatal("LIVEPEER_ETH_KEYSTORE_PASSWORD should not remain in service env")
	}
	if got := env["LP_ETHPASSWORD"]; got != "/var/lib/frameworks/livepeer-gateway/eth-password" {
		t.Fatalf("LP_ETHPASSWORD got %v, want the password file path", got)
	}
	if got := vars["go_service_livepeer_expected_keystore_path"]; got != "/var/lib/frameworks/livepeer-gateway/keystore/key.json" {
		t.Fatalf("unexpected expected keystore path: %v", got)
	}
	if got := vars["go_service_livepeer_expected_keystore_dir"]; got != "/var/lib/frameworks/livepeer-gateway/keystore" {
		t.Fatalf("unexpected expected keystore dir: %v", got)
	}
}

func TestLivepeerNativeArgsIgnoreEmptyOptionalFlags(t *testing.T) {
	args := livepeerNativeArgs("livepeer-signer", map[string]string{
		"rtmp_addr":                     "",
		"max_total_ev":                  "  ",
		"remote_signer_headers":         "",
		"remote_signer_webhook_url":     "",
		"remote_signer_webhook_headers": "",
		"remote_signer_allow_no_auth":   "",
	}, nil)
	assertStringSlice(t, args, []string{"-remoteSigner", "-rtmpAddr="})
}

func TestLivepeerNativeSandboxAppliesOnlyToGatewayAndSigner(t *testing.T) {
	for _, serviceName := range []string{"livepeer-gateway", "livepeer-signer"} {
		vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
			ServiceName: serviceName,
			DefaultPort: 8935,
		}, inventory.Host{Name: "media-1"}, ServiceConfig{
			Mode: "native", BinaryURL: "https://example.test/livepeer.tar.gz", Metadata: map[string]any{},
		}, RoleBuildHelpers{})
		if err != nil {
			t.Fatalf("%s vars: %v", serviceName, err)
		}
		if got := vars["go_service_sandbox"]; got != true {
			t.Fatalf("%s sandbox=%v, want true", serviceName, got)
		}
	}
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "foghorn", DefaultPort: 18008,
	}, inventory.Host{Name: "media-1"}, ServiceConfig{
		Mode: "native", BinaryURL: "https://example.test/foghorn.tar.gz", Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatal(err)
	}
	if got := vars["go_service_sandbox"]; got != false {
		t.Fatalf("non-Livepeer sandbox=%v, want false", got)
	}
}

func TestServiceNativeVarsInstallsSkipperSources(t *testing.T) {
	vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{
		ServiceName: "skipper",
		DefaultPort: 18018,
	}, inventory.Host{Name: "central-eu-1"}, ServiceConfig{
		Mode:      "native",
		Version:   "vtest",
		BinaryURL: "https://example.test/skipper.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}

	files, ok := vars["go_service_files"].([]map[string]string)
	if !ok {
		t.Fatalf("go_service_files got %T, want []map[string]string", vars["go_service_files"])
	}
	paths := map[string]bool{}
	for _, file := range files {
		paths[file["path"]] = true
	}
	if !paths["/etc/skipper/sitemaps/frameworks.txt"] {
		t.Fatalf("expected /etc/skipper/sitemaps/frameworks.txt in %v", paths)
	}
	if !paths["/etc/skipper/faq/protocol-selection.md"] {
		t.Fatalf("expected /etc/skipper/faq/protocol-selection.md in %v", paths)
	}
	env, ok := vars["go_service_env"].(map[string]any)
	if !ok {
		t.Fatalf("go_service_env got %T, want map[string]any", vars["go_service_env"])
	}
	if got := env["SKIPPER_SITEMAPS_DIR"]; got != "/etc/skipper/sitemaps" {
		t.Fatalf("SKIPPER_SITEMAPS_DIR = %v, want /etc/skipper/sitemaps", got)
	}
}

func TestGoServiceInstallSentinelPathMatchesArtifactIdentity(t *testing.T) {
	got := goServiceInstallSentinelPath("foghorn", "sha512:abc", "https://example.test/foghorn.tar.gz")
	want := "/opt/frameworks/foghorn/.installed-24c1d9e46d367916f985c5cb16c7576769a1671490e332bd61a7b7b66356e6c8"
	if got != want {
		t.Fatalf("goServiceInstallSentinelPath got %q, want %q", got, want)
	}
}

func TestRenderGoServiceEnvFileMatchesRoleOrderingAndQuoting(t *testing.T) {
	got := renderGoServiceEnvFile(map[string]string{
		"Z_LAST":    "plain",
		"A_FIRST":   "hello world",
		"lower_key": "mixed case ordering",
		"M_QUOTE":   "can't",
		"N_MULTI":   "line1\nline2",
		"EMPTY":     "",
		"COLON_OK":  "host:1234/path",
	})
	want := "A_FIRST='hello world'\n" +
		"COLON_OK=host:1234/path\n" +
		"EMPTY=''\n" +
		"lower_key='mixed case ordering'\n" +
		"M_QUOTE='can'\"'\"'t'\n" +
		"N_MULTI='line1\\nline2'\n" +
		"Z_LAST=plain\n"
	if got != want {
		t.Fatalf("renderGoServiceEnvFile mismatch:\nwant %q\ngot  %q", want, got)
	}
}

// A FrameWorks service that outgrows its cgroup cap is killed alone by a
// memcg OOM instead of draining the page cache of co-located Kafka and Valkey
// into a global OOM. go-livepeer, Metabase and Grafana are sized by their
// own workloads and keep no cap.
func TestGoServiceUnitCapsOnlyFrameWorksServiceMemory(t *testing.T) {
	render := func(serviceName string) (any, string) {
		vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{ServiceName: serviceName, DefaultPort: 18000},
			inventory.Host{Name: "regional-1"}, ServiceConfig{Mode: "native", BinaryURL: "https://example.test/" + serviceName + ".tar.gz", EnvVars: map[string]string{}, Metadata: map[string]any{}},
			RoleBuildHelpers{})
		if err != nil {
			t.Fatalf("%s vars: %v", serviceName, err)
		}
		return vars["go_service_memory_max"], renderGoServiceUnit(serviceName, nil, false, false, nil)
	}
	for _, serviceName := range []string{"bridge", "foghorn", "periscope-query"} {
		if limit, unit := render(serviceName); limit != "40%" || !strings.Contains(unit, "\nMemoryMax=40%\n") {
			t.Fatalf("%s: go_service_memory_max=%v, unit:\n%s", serviceName, limit, unit)
		}
	}
	for _, serviceName := range []string{"livepeer-gateway", "livepeer-signer", "metabase", "grafana"} {
		if limit, unit := render(serviceName); limit != "" || strings.Contains(unit, "MemoryMax") {
			t.Fatalf("%s must carry no memory cap: go_service_memory_max=%v, unit:\n%s", serviceName, limit, unit)
		}
	}
	template := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/go_service/templates/service.j2")
	if !strings.Contains(template, "MemoryMax={{ go_service_memory_max }}") {
		t.Fatalf("service.j2 does not render go_service_memory_max:\n%s", template)
	}
}

func TestRenderGoServiceUnitIncludesExecReloadOnlyWhenSupported(t *testing.T) {
	withReload := renderGoServiceUnit("foghorn", []string{"--flag", "value with space"}, true, false, nil)
	if !strings.Contains(withReload, "ExecReload=/bin/kill -HUP $MAINPID\n") {
		t.Fatalf("reload-capable unit missing ExecReload:\n%s", withReload)
	}
	if !strings.Contains(withReload, "ExecStart=/opt/frameworks/foghorn/foghorn --flag 'value with space'\n") {
		t.Fatalf("unit did not shell-quote ExecStart args:\n%s", withReload)
	}
	withoutReload := renderGoServiceUnit("foghorn", nil, false, false, nil)
	if strings.Contains(withoutReload, "ExecReload=") {
		t.Fatalf("restart-only unit should not contain ExecReload:\n%s", withoutReload)
	}
}

func TestRenderGoServiceUnitMatchesSandboxDirectives(t *testing.T) {
	unit := renderGoServiceUnit(
		"livepeer-gateway",
		[]string{"-network", "offchain"},
		false,
		true,
		[]string{"/var/lib/frameworks/livepeer-gateway", "/var/lib/frameworks/livepeer-gateway/keystore"},
	)
	for _, want := range []string{
		"NoNewPrivileges=yes\n",
		"ProtectSystem=strict\n",
		"UMask=0077\n",
		"ReadWritePaths=/var/lib/frameworks/livepeer-gateway /var/lib/frameworks/livepeer-gateway/keystore\n",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("sandboxed unit missing %q:\n%s", want, unit)
		}
	}
}

func assertStringSlice(t *testing.T, got any, want []string) {
	t.Helper()
	gotSlice, ok := got.([]string)
	if !ok {
		t.Fatalf("got %T, want []string", got)
	}
	if len(gotSlice) != len(want) {
		t.Fatalf("got %v, want %v", gotSlice, want)
	}
	for i := range want {
		if gotSlice[i] != want[i] {
			t.Fatalf("got %v, want %v", gotSlice, want)
		}
	}
}

// The gateway's telemetry spool lives in a state directory the go_service role
// creates for the service user and the sandbox lets it write, never in a home
// directory the unit happens to inherit.
func TestLivepeerGatewayTelemetrySpoolIsAManagedStateDir(t *testing.T) {
	cfg := genericServiceRoleConfig("livepeer-gateway", 8935)
	spool := "/var/lib/frameworks/livepeer-gateway/frameworks-telemetry"
	if !slices.Contains(cfg.StateDirs, spool) {
		t.Fatalf("gateway state dirs %v lack the telemetry spool %s", cfg.StateDirs, spool)
	}
	vars, err := serviceNativeVars(context.Background(), cfg, inventory.Host{Name: "media-1"}, ServiceConfig{
		Mode: "native", BinaryURL: "https://example.test/livepeer.tar.gz", EnvVars: map[string]string{"network": "arbitrum-one-mainnet"}, Metadata: map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("gateway vars: %v", err)
	}
	assertStringSlice(t, vars["go_service_state_dirs"], cfg.StateDirs)
	if got := stringMapFromAny(vars["go_service_env"])["FRAMEWORKS_TELEMETRY_SPOOL_DIR"]; got != spool {
		t.Fatalf("FRAMEWORKS_TELEMETRY_SPOOL_DIR = %q, want %s", got, spool)
	}
	unit := renderGoServiceUnit("livepeer-gateway", stringSliceFromAny(vars["go_service_args"]), false, true, cfg.StateDirs)
	if !strings.Contains(unit, spool) {
		t.Fatalf("the sandboxed unit cannot write the spool:\n%s", unit)
	}

	signer := genericServiceRoleConfig("livepeer-signer", 8935)
	if slices.Contains(signer.StateDirs, "/var/lib/frameworks/livepeer-signer/frameworks-telemetry") {
		t.Fatalf("the signer emits no gateway telemetry: %v", signer.StateDirs)
	}
}

// Every FrameWorks Go service sits behind the host's reverse proxy or is
// dialed by mesh peers. A native listener on the LAN or public interface
// would bypass the proxy's TLS and client-IP headers, so the native render
// binds every one to loopback and the host's WireGuard address. A service
// whose typed configuration has no BIND_ADDRS would bind every interface.
func TestServiceNativeVarsBindsEveryGoServiceToLoopbackAndMesh(t *testing.T) {
	render := func(serviceName string, host inventory.Host, env map[string]string) map[string]string {
		t.Helper()
		vars, err := serviceNativeVars(context.Background(), ServiceRoleConfig{ServiceName: serviceName, DefaultPort: 18000}, host, ServiceConfig{
			Mode:      "native",
			BinaryURL: "http://example.invalid/" + serviceName + ".tar.gz",
			EnvVars:   env,
			Metadata:  map[string]any{},
		}, RoleBuildHelpers{})
		if err != nil {
			t.Fatalf("serviceNativeVars %s: %v", serviceName, err)
		}
		return stringMapFromAny(vars["go_service_env"])
	}
	// Services the schema does not describe are not FrameWorks Go binaries:
	// go-livepeer binds its own http_addr/cli_addr flags, and the interface
	// apps and Grafana/Metabase run only as Compose stacks.
	notGoBinaries := map[string]bool{
		"livepeer-gateway": true, "livepeer-signer": true, "chartroom": true, "foredeck": true,
		"logbook": true, "metabase": true, "grafana": true,
	}
	meshHost := inventory.Host{Name: "regional-eu-1", WireguardIP: "10.88.0.1"}
	for _, serviceName := range genericServiceRoles {
		if notGoBinaries[serviceName] {
			if ReadsBindAddrs(serviceName) {
				t.Fatalf("%s is listed as not a FrameWorks Go binary but reads BIND_ADDRS", serviceName)
			}
			continue
		}
		if !ReadsBindAddrs(serviceName) {
			t.Fatalf("%s does not read BIND_ADDRS, so its native listeners bind every interface", serviceName)
		}
		if got := render(serviceName, meshHost, nil)["BIND_ADDRS"]; got != "127.0.0.1,10.88.0.1" {
			t.Fatalf("%s BIND_ADDRS with mesh = %q, want 127.0.0.1,10.88.0.1", serviceName, got)
		}
		if got := render(serviceName, inventory.Host{Name: "single"}, nil)["BIND_ADDRS"]; got != "127.0.0.1" {
			t.Fatalf("%s BIND_ADDRS on a single host without mesh = %q, want 127.0.0.1", serviceName, got)
		}
		if !LocalUpstreamOnLoopbackAndMesh(serviceName, "native") {
			t.Fatalf("%s binds loopback and the mesh natively, but a docker-mode proxy would route it through the Docker gateway", serviceName)
		}
	}
	explicit := map[string]string{"BIND_ADDRS": "127.0.0.1"}
	if got := render("bridge", meshHost, explicit)["BIND_ADDRS"]; got != "127.0.0.1" {
		t.Fatalf("BIND_ADDRS operator override = %q, want 127.0.0.1", got)
	}
}

// A container must bind every interface of its own network namespace; the
// published ports restrict the host addresses. BIND_ADDRS from shared env
// would bind the container to addresses it does not have.
func TestServiceComposeVarsDropsBindAddrs(t *testing.T) {
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{ServiceName: "commodore", DefaultPort: 18001, DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-commodore:test"},
		inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.2"},
		ServiceConfig{Mode: "docker", EnvVars: map[string]string{"BIND_ADDRS": "127.0.0.1,10.88.0.2"}, Metadata: map[string]any{}}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}
	if got, ok := vars["compose_stack_env"].(map[string]any)["BIND_ADDRS"]; ok {
		t.Fatalf("compose env carries BIND_ADDRS=%v", got)
	}
}

// In docker mode Bridge binds every interface inside its container, so the
// host publishes its port only on loopback and the mesh address.
func TestServiceComposeVarsPublishesBridgeOnLoopbackAndMesh(t *testing.T) {
	render := func(serviceName string, host inventory.Host) map[string]any {
		t.Helper()
		vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
			ServiceName:  serviceName,
			DefaultPort:  18000,
			DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-bridge:test",
		}, host, ServiceConfig{Mode: "docker", Metadata: map[string]any{}}, RoleBuildHelpers{})
		if err != nil {
			t.Fatalf("serviceComposeVars: %v", err)
		}
		return vars["compose_stack_service"].(map[string]any)
	}

	if got := composePortSpecs(t, render("bridge", inventory.Host{Name: "regional-eu-1", WireguardIP: "10.88.0.1"})); !reflect.DeepEqual(got, []string{"127.0.0.1:18000:18000", "10.88.0.1:18000:18000"}) {
		t.Fatalf("bridge ports with mesh = %#v, want loopback and mesh", got)
	}
	if got := composePortSpecs(t, render("bridge", inventory.Host{Name: "regional-eu-1"})); !reflect.DeepEqual(got, []string{"127.0.0.1:18000:18000"}) {
		t.Fatalf("bridge ports without mesh = %#v, want loopback", got)
	}
	if got := composePortSpecs(t, render("commodore", inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.2"})); !reflect.DeepEqual(got, []string{"127.0.0.1:18000:18000", "10.88.0.2:18000:18000", "127.0.0.1:19001:19001", "10.88.0.2:19001:19001"}) {
		t.Fatalf("commodore ports = %#v, want its HTTP and gRPC ports on loopback and mesh", got)
	}

	tmpl := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/compose_stack/templates/generic-compose.yml.j2")
	for _, want := range []string{
		"{% for published in compose_stack_service.ports %}",
		"{% for addr in published.addrs %}",
		`- "{{ addr }}:{{ published.port }}:{{ container_port }}"`,
		`- "{{ published.port }}:{{ container_port }}"`,
	} {
		if !strings.Contains(tmpl, want) {
			t.Errorf("generic-compose.yml.j2 does not publish every port per address; missing %q", want)
		}
	}
}

// composePortSpecs renders compose_stack_service.ports the way
// generic-compose.yml.j2 writes them: addr:host:container per address, or
// host:container on every interface.
func composePortSpecs(t *testing.T, service map[string]any) []string {
	t.Helper()
	ports, ok := service["ports"].([]map[string]any)
	if !ok {
		t.Fatalf("compose_stack_service.ports = %#v, want a list of published ports", service["ports"])
	}
	var specs []string
	for _, published := range ports {
		addrs, _ := published["addrs"].([]string)
		if len(addrs) == 0 {
			specs = append(specs, fmt.Sprintf("%v:%v", published["port"], published["container_port"]))
			continue
		}
		for _, addr := range addrs {
			specs = append(specs, fmt.Sprintf("%s:%v:%v", addr, published["port"], published["container_port"]))
		}
	}
	return specs
}

// meshPublished is ports published on loopback and the test host's WireGuard
// address 10.88.0.3.
func meshPublished(ports ...int) []string {
	var specs []string
	for _, port := range ports {
		specs = append(specs, fmt.Sprintf("127.0.0.1:%d:%d", port, port), fmt.Sprintf("10.88.0.3:%d:%d", port, port))
	}
	return specs
}

// Staging v0.3.13-rc10: docker-mode grafana :3000, metabase :3001 and the
// chartroom, foredeck and logbook frontends answered on the LAN, and with no
// host firewall in front of Docker's forwarding rules a public-IP host would
// serve them past nginx/Caddy. Every Compose-deployed listener is published on
// loopback (the host's proxy, vmagent, the rollout gate) and the WireGuard
// address (a docker-mode proxy, peer backups, mesh clients), never on every
// interface.
func TestServiceComposeVarsNeverPublishesOnEveryInterface(t *testing.T) {
	cases := []struct {
		service       string
		port          int
		containerPort int
		want          []string
	}{
		{"grafana", 3000, 0, meshPublished(3000)},
		{"metabase", 3001, 3000, []string{"127.0.0.1:3001:3000", "10.88.0.3:3001:3000"}},
		{"chartroom", 18030, 0, meshPublished(18030)},
		{"foredeck", 18031, 0, meshPublished(18031)},
		{"logbook", 18033, 0, meshPublished(18033)},
		{"steward", 18032, 0, meshPublished(18032)},
		{"chandler", 18020, 0, meshPublished(18020)},
		{"periscope-ingest", 18005, 0, meshPublished(18005)},
		{"periscope-metering", 18021, 0, meshPublished(18021)},
	}
	for _, tc := range cases {
		t.Run(tc.service, func(t *testing.T) {
			for _, host := range []inventory.Host{{Name: "core-1", WireguardIP: "10.88.0.3"}, {Name: "core-1"}} {
				// Metabase reaches the host's Postgres on the WireGuard
				// address, so it needs one.
				if tc.service == "metabase" && host.WireguardIP == "" {
					continue
				}
				vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
					ServiceName:   tc.service,
					DefaultPort:   tc.port,
					ContainerPort: tc.containerPort,
					DefaultImage:  "ghcr.io/livepeer-frameworks/frameworks-" + tc.service + ":test",
				}, host, ServiceConfig{Mode: "docker", Metadata: map[string]any{}}, RoleBuildHelpers{})
				if err != nil {
					t.Fatalf("serviceComposeVars: %v", err)
				}
				got := composePortSpecs(t, vars["compose_stack_service"].(map[string]any))
				want := tc.want
				if host.WireguardIP == "" {
					want = nil
					for _, spec := range tc.want {
						if strings.HasPrefix(spec, "127.0.0.1:") {
							want = append(want, spec)
						}
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("host %+v: ports = %#v, want %#v", host, got, want)
				}
			}
		})
	}
}

// Listmonk and Chatwoot render their own compose files; both publish their
// port on loopback and the WireGuard address only, and tell compose_stack so
// it enables the non-local binds the mesh address needs at boot.
func TestSupportStacksPublishOnLoopbackAndMeshOnly(t *testing.T) {
	host := inventory.Host{Name: "support-1", WireguardIP: "10.88.0.3"}
	listmonk, err := listmonkRoleVars(context.Background(), host, ServiceConfig{Image: "listmonk/listmonk:v6.1.0@sha256:" + strings.Repeat("a", 64)}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("listmonkRoleVars: %v", err)
	}
	chatwoot, err := chatwootRoleVars(context.Background(), host, ServiceConfig{Image: "chatwoot/chatwoot:v4.13.0@sha256:" + strings.Repeat("b", 64)}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("chatwootRoleVars: %v", err)
	}
	want := []string{"127.0.0.1", "10.88.0.3"}
	if got := listmonk["listmonk_publish_addrs"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("listmonk_publish_addrs = %#v, want %#v", got, want)
	}
	if got := chatwoot["chatwoot_publish_addrs"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("chatwoot_publish_addrs = %#v, want %#v", got, want)
	}
	for role, port := range map[string]string{"listmonk": "{{ listmonk_port }}:9000", "chatwoot": "{{ chatwoot_port }}:3000"} {
		tmpl := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+role+"/templates/compose.yml.j2")
		if strings.Contains(tmpl, `- "`+port+`"`) {
			t.Errorf("%s compose publishes %s on every interface", role, port)
		}
		if !strings.Contains(tmpl, "{% for addr in "+role+"_publish_addrs %}") || !strings.Contains(tmpl, `- "{{ addr }}:`+port+`"`) {
			t.Errorf("%s compose does not publish per address:\n%s", role, tmpl)
		}
		defaults := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+role+"/defaults/main.yml")
		if !strings.Contains(defaults, role+`_publish_addrs: ["127.0.0.1"]`) {
			t.Errorf("%s defaults must publish on loopback when no addresses are given", role)
		}
		tasks := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/"+role+"/tasks/main.yml")
		if !strings.Contains(tasks, "compose_stack_publish_addrs: \"{{ "+role+"_publish_addrs }}\"") {
			t.Errorf("%s does not hand its publish addresses to compose_stack", role)
		}
	}
	install := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/compose_stack/tasks/install.yml")
	if !strings.Contains(install, "compose_stack_publish_addrs | default([]) | length > 0") {
		t.Fatal("compose_stack does not enable non-local binds for explicit-content stacks publishing on given addresses")
	}
}

// A docker-mode service publishes every port its binary listens on, bound as
// the native render binds them, and mounts the directories of its internal-CA
// trust bundle and leaf read-only, so its internal TLS listeners serve and
// its clients verify peers as they do natively.
func TestServiceComposeVarsPublishesEveryListenerAndMountsInternalPKI(t *testing.T) {
	host := inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.3"}
	pkiEnv := func(service string) map[string]string {
		return map[string]string{
			"GRPC_TLS_CA_PATH":   "/etc/frameworks/pki/ca.crt",
			"GRPC_TLS_CERT_PATH": "/etc/frameworks/pki/services/" + service + "/tls.crt",
			"GRPC_TLS_KEY_PATH":  "/etc/frameworks/pki/services/" + service + "/tls.key",
		}
	}
	cases := []struct {
		service string
		port    int
		env     map[string]string
		want    []string
	}{
		{"network-observer", 18024, map[string]string{"NETWORK_OBSERVER_PORT": "18024"}, []string{
			"127.0.0.1:18024:18024", "10.88.0.3:18024:18024", "127.0.0.1:18034:18034", "10.88.0.3:18034:18034",
		}},
		{"commodore", 18001, nil, meshPublished(18001, 19001)},
		{"quartermaster", 18002, nil, meshPublished(18002, 19002)},
		{"purser", 18003, nil, meshPublished(18003, 19003)},
		{"periscope-query", 18004, nil, meshPublished(18004, 19004)},
		{"signalman", 18009, nil, meshPublished(18009, 19005)},
		{"skipper", 18018, nil, meshPublished(18018, 19007)},
		{"deckhand", 18015, nil, meshPublished(18015, 19006)},
		{"navigator", 18010, map[string]string{"NAVIGATOR_PORT": "18010", "NAVIGATOR_GRPC_PORT": "18011"}, meshPublished(18010, 18011)},
		{"lookout", 18022, nil, meshPublished(18022, 19008)},
		{"bosun", 18013, nil, meshPublished(18013, 19009)},
		{"decklog", 18006, nil, meshPublished(18006, 18026)},
		// Only Foghorn's external gRPC listener, which edges outside the mesh
		// dial, is published on every interface.
		{"foghorn", 18008, map[string]string{
			"FOGHORN_INTERNAL_GRPC_BIND_ADDR": ":18019", "FOGHORN_EXTERNAL_GRPC_BIND_ADDR": ":18029",
			"FOGHORN_INTERNAL_HTTP_PORT": "18027", "FOGHORN_INTERNAL_HTTP_BIND_ADDR": "127.0.0.1",
		}, append(meshPublished(18008, 18019), "18029:18029", "127.0.0.1:18027:18027")},
	}
	for _, tc := range cases {
		t.Run(tc.service, func(t *testing.T) {
			env := pkiEnv(tc.service)
			maps.Copy(env, tc.env)
			vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{
				ServiceName:  tc.service,
				DefaultPort:  tc.port,
				DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-" + tc.service + ":test",
			}, host, ServiceConfig{Mode: "docker", EnvVars: env, Metadata: map[string]any{
				"internal_ca_bundle_pem": "CA PEM",
				"internal_tls_cert_pem":  "LEAF PEM",
				"internal_tls_key_pem":   "KEY PEM",
			}}, RoleBuildHelpers{})
			if err != nil {
				t.Fatalf("serviceComposeVars: %v", err)
			}
			service := vars["compose_stack_service"].(map[string]any)
			if got := composePortSpecs(t, service); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ports = %#v, want %#v", got, tc.want)
			}
			var pkiMounts []string
			for _, volume := range service["volumes"].([]string) {
				if strings.Contains(volume, "/etc/frameworks/pki") {
					pkiMounts = append(pkiMounts, volume)
				}
			}
			if !reflect.DeepEqual(pkiMounts, []string{"/etc/frameworks/pki:/etc/frameworks/pki:ro"}) {
				t.Fatalf("volumes = %#v, want the internal PKI directory mounted read-only once", service["volumes"])
			}
			pki, _ := vars["compose_stack_pki"].(map[string]any)
			want := map[string]any{
				"ca_path":       "/etc/frameworks/pki/ca.crt",
				"cert_path":     "/etc/frameworks/pki/services/" + tc.service + "/tls.crt",
				"key_path":      "/etc/frameworks/pki/services/" + tc.service + "/tls.key",
				"ca_bundle_pem": "CA PEM",
				"cert_pem":      "LEAF PEM",
				"key_pem":       "KEY PEM",
			}
			if !reflect.DeepEqual(pki, want) {
				t.Fatalf("compose_stack_pki = %#v, want %#v", pki, want)
			}
			if tc.service == "foghorn" {
				if got := vars["compose_stack_env"].(map[string]any)["FOGHORN_INTERNAL_HTTP_BIND_ADDR"]; got != "0.0.0.0" {
					t.Fatalf("FOGHORN_INTERNAL_HTTP_BIND_ADDR = %v, want 0.0.0.0 inside the container behind its loopback publish", got)
				}
			}
		})
	}

	// Without a leaf the observer opens no internal HTTPS listener, and a
	// service without internal TLS mounts nothing.
	vars, err := serviceComposeVars(context.Background(), ServiceRoleConfig{ServiceName: "network-observer", DefaultPort: 18024, DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-network-observer:test"},
		host, ServiceConfig{Mode: "docker", Metadata: map[string]any{}}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}
	service := vars["compose_stack_service"].(map[string]any)
	if got := composePortSpecs(t, service); !reflect.DeepEqual(got, []string{"127.0.0.1:18024:18024", "10.88.0.3:18024:18024"}) {
		t.Fatalf("observer ports without a leaf = %#v", got)
	}
	if got := service["volumes"]; !reflect.DeepEqual(got, []string{}) {
		t.Fatalf("volumes without internal TLS = %#v, want none", got)
	}
	if got := vars["compose_stack_pki"]; !reflect.DeepEqual(got, map[string]any{}) {
		t.Fatalf("compose_stack_pki without internal TLS = %#v, want empty", got)
	}

	tmpl := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/compose_stack/templates/generic-compose.yml.j2")
	if !strings.Contains(tmpl, "group_add:") || !strings.Contains(tmpl, `- "{{ compose_stack_pki_gid }}"`) {
		t.Fatalf("generic-compose.yml.j2 does not join the PKI read group:\n%s", tmpl)
	}
	tasks := readRepoFile(t, "ansible/collections/ansible_collections/frameworks/infra/roles/compose_stack/tasks/main.yml")
	if pkiAt, installAt := strings.Index(tasks, "import_tasks: pki.yml"), strings.Index(tasks, "import_tasks: install.yml"); pkiAt < 0 || pkiAt > installAt {
		t.Fatalf("compose_stack must bootstrap internal PKI before it applies the stack:\n%s", tasks)
	}
}

// The network observer has no public listener: Bridge reaches its internal
// HTTPS API and Quartermaster its health port over the mesh, and external
// probers only through Bridge's relay. Both render paths keep its ports off
// the LAN and public interfaces.
func TestNetworkObserverBindsToLoopbackAndMesh(t *testing.T) {
	host := inventory.Host{Name: "central-eu-1", WireguardIP: "10.88.0.3"}
	cfg := ServiceRoleConfig{ServiceName: "network-observer", DefaultPort: 18024, DefaultImage: "ghcr.io/livepeer-frameworks/frameworks-network-observer:test"}

	native, err := serviceNativeVars(context.Background(), cfg, host, ServiceConfig{
		Mode:      "native",
		BinaryURL: "http://example.invalid/network-observer.tar.gz",
		Metadata:  map[string]any{},
	}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceNativeVars: %v", err)
	}
	env := stringMapFromAny(native["go_service_env"])
	if got := env["BIND_ADDRS"]; got != "127.0.0.1,10.88.0.3" {
		t.Fatalf("BIND_ADDRS = %q, want 127.0.0.1,10.88.0.3", got)
	}

	compose, err := serviceComposeVars(context.Background(), cfg, host, ServiceConfig{Mode: "docker", Metadata: map[string]any{}}, RoleBuildHelpers{})
	if err != nil {
		t.Fatalf("serviceComposeVars: %v", err)
	}
	if got := composePortSpecs(t, compose["compose_stack_service"].(map[string]any)); !reflect.DeepEqual(got, []string{"127.0.0.1:18024:18024", "10.88.0.3:18024:18024"}) {
		t.Fatalf("observer ports = %#v, want loopback and mesh", got)
	}
}
