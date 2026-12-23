package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"frameworks/cli/pkg/clusterderive"
	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
	"frameworks/cli/pkg/provisioner"
	"frameworks/cli/pkg/remoteaccess"
	"frameworks/cli/pkg/watchdog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ingress"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/servicedefs"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/topology"

	"github.com/spf13/cobra"
)

// testSharedSecrets provides the required shared platform secrets for test env files.
const testSharedSecrets = "SERVICE_TOKEN=test-token\n" +
	"DATABASE_RUNTIME_PASSWORD=test-runtime-db-password\n" +
	"JWT_SECRET=test-jwt\n" +
	"PASSWORD_RESET_SECRET=test-reset\n" +
	"FIELD_ENCRYPTION_KEY=test-enc\n" +
	"USAGE_HASH_SECRET=test-hash\n" +
	"TELEMETRY_TOKEN_SECRET=abababababababababababababababababababababababababababababababab\n" +
	"FOGHORN_STATE_ENCRYPTION_KEY=cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd\n" +
	"MEDIA_AUTHORITY_SEAL_ROOT_SECRET=abababababababababababababababababababababababababababababababab\n" +
	"MEDIA_AUTHORITY_SIGNING_KEY_ID=dev-media-authority-1\n" +
	"MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64=LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1DNENBUUF3QlFZREsyVndCQ0lFSUoxaHNaM3YvVnBndW9SSzlKTHNMTVJFU2NWcGV6SnBHWEE3ckFNY3JuOWcKLS0tLS1FTkQgUFJJVkFURSBLRVktLS0tLQo=\n" +
	"MEDIA_AUTHORITY_TRUST_SET={\"dev-media-authority-1\":\"11qYAYKxCrfVS/7TyWQHOg7hcvPapiMlrwIaaPcHURo=\"}\n" +
	"LISTMONK_API_USERNAME=frameworks-api\n" +
	"LISTMONK_API_TOKEN=listmonk-api-token\n"

func testEdgeTelemetryPrivateKeyB64(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatalf("generate telemetry test key: %v", err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal telemetry test key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	return base64.StdEncoding.EncodeToString(pemBytes)
}

type fakeFoghornClusterAssigner struct {
	calls     []*quartermasterpb.AssignServiceToClusterRequest
	drains    []*quartermasterpb.DrainServiceInstanceRequest
	services  []*quartermasterpb.Service
	instances map[string][]*quartermasterpb.ServiceInstance
	errFor    map[string]error
}

func TestValidateProductionServiceEnvRequiresSharedTelemetrySecretForBridge(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "production"}
	if err := validateProductionServiceEnv(manifest, "bridge", map[string]string{}); err == nil || !strings.Contains(err.Error(), "TELEMETRY_TOKEN_SECRET") {
		t.Fatalf("missing secret error = %v", err)
	}
	if err := validateProductionServiceEnv(manifest, "bridge", map[string]string{
		"TELEMETRY_TOKEN_SECRET": strings.Repeat("ab", 32),
	}); err != nil {
		t.Fatalf("valid secret rejected: %v", err)
	}
	if err := validateProductionServiceEnv(&inventory.Manifest{Profile: "dev"}, "bridge", map[string]string{}); err != nil {
		t.Fatalf("dev bridge must allow missing secret: %v", err)
	}
}

func TestValidateProductionServiceEnvRequiresMeteringSourceIdentity(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "production"}
	valid := map[string]string{
		"METERING_SOURCE_ID":     "periscope-default",
		"METERING_SOURCE_REGION": "eu-west",
	}
	if err := validateProductionServiceEnv(manifest, "periscope-metering", valid); err != nil {
		t.Fatalf("valid metering source rejected: %v", err)
	}

	for name, env := range map[string]map[string]string{
		"missing_id":     {"METERING_SOURCE_REGION": "eu-west"},
		"missing_region": {"METERING_SOURCE_ID": "periscope-default"},
		"invalid_id":     {"METERING_SOURCE_ID": "Periscope EU", "METERING_SOURCE_REGION": "eu-west"},
		"invalid_region": {"METERING_SOURCE_ID": "periscope-default", "METERING_SOURCE_REGION": "EU West"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateProductionServiceEnv(manifest, "periscope-metering", env); err == nil {
				t.Fatal("invalid metering source config accepted")
			}
		})
	}
	if err := validateProductionServiceEnv(&inventory.Manifest{Profile: "dev"}, "periscope-metering", nil); err != nil {
		t.Fatalf("dev metering source may use process defaults: %v", err)
	}
}

var testPurserSupplierIdentity = map[string]string{
	"SUPPLIER_NAME":                "FrameWorks B.V.",
	"SUPPLIER_ADDRESS":             "Street 1, 1000 AA Amsterdam",
	"SUPPLIER_VAT_NUMBER":          "NL000000000B01",
	"SUPPLIER_REGISTRATION_NUMBER": "00000000",
	"SUPPLIER_COUNTRY":             "NL",
}

// Purser refuses to start outside development without the supplier identity,
// so a non-dev deploy is refused before it reaches the host.
func TestValidateProductionPurserRequiresTheSupplierIdentity(t *testing.T) {
	valid := map[string]string{"DATABASE_HOST": "postgres.internal", "DATABASE_PASSWORD": "test-password"}
	maps.Copy(valid, testPurserSupplierIdentity)
	staging := &inventory.Manifest{Profile: "staging"}
	if err := validateProductionServiceEnv(staging, "purser", valid); err != nil {
		t.Fatalf("complete supplier identity rejected: %v", err)
	}
	for key := range testPurserSupplierIdentity {
		t.Run("missing "+key, func(t *testing.T) {
			env := maps.Clone(valid)
			delete(env, key)
			if err := validateProductionServiceEnv(staging, "purser", env); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("missing %s accepted: %v", key, err)
			}
		})
	}
	t.Run("country that is no ISO code", func(t *testing.T) {
		env := maps.Clone(valid)
		env["SUPPLIER_COUNTRY"] = "Netherlands"
		if err := validateProductionServiceEnv(staging, "purser", env); err == nil || !strings.Contains(err.Error(), "SUPPLIER_COUNTRY") {
			t.Fatalf("invalid SUPPLIER_COUNTRY accepted: %v", err)
		}
	})
	if err := validateProductionServiceEnv(&inventory.Manifest{Profile: "dev"}, "purser", nil); err != nil {
		t.Fatalf("a dev deploy needs no supplier identity: %v", err)
	}
}

func TestValidateProductionPurserRequiresCompleteLivepeerFundingConfig(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "production"}
	valid := map[string]string{
		"DATABASE_HOST": "postgres.internal", "DATABASE_PASSWORD": "test-password",
		"LIVEPEER_DEPOSIT_MONITOR_ENABLED": "true", "ARBITRUM_RPC_ENDPOINT": "https://arb.example",
		"X402_GAS_WALLET_ADDRESS": "0x1111111111111111111111111111111111111111",
		"X402_GAS_WALLET_PRIVKEY": "encrypted-at-rest-test-value",
	}
	maps.Copy(valid, testPurserSupplierIdentity)
	if err := validateProductionServiceEnv(manifest, "purser", valid); err != nil {
		t.Fatalf("complete Livepeer funding config rejected: %v", err)
	}
	for _, key := range []string{"ARBITRUM_RPC_ENDPOINT", "X402_GAS_WALLET_ADDRESS", "X402_GAS_WALLET_PRIVKEY"} {
		t.Run("missing "+key, func(t *testing.T) {
			env := maps.Clone(valid)
			delete(env, key)
			if err := validateProductionServiceEnv(manifest, "purser", env); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("missing %s accepted: %v", key, err)
			}
		})
	}
}

func TestValidateProductionServiceEnvBasemapConfiguration(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "production", RootDomain: "example.net"}
	withAddresses := func(serviceID string, env map[string]string) map[string]string {
		env["FROM_EMAIL"] = "info@example.net"
		applyWebAppPublicAddresses(manifest, serviceID, env)
		return env
	}
	for _, serviceID := range []string{"chartroom", "foredeck"} {
		t.Run(serviceID+" carto", func(t *testing.T) {
			env := map[string]string{
				"BASEMAP_PROVIDER":          "carto",
				"BASEMAP_STYLE":             "dark-matter",
				"CARTO_BASEMAP_BROWSER_KEY": "synthetic-key",
			}
			if err := validateProductionServiceEnv(manifest, serviceID, withAddresses(serviceID, env)); err != nil {
				t.Fatalf("valid CARTO configuration rejected: %v", err)
			}
		})
		t.Run(serviceID+" openfreemap", func(t *testing.T) {
			env := map[string]string{
				"BASEMAP_PROVIDER": "openfreemap",
				"BASEMAP_STYLE":    "dark",
			}
			if err := validateProductionServiceEnv(manifest, serviceID, withAddresses(serviceID, env)); err != nil {
				t.Fatalf("valid OpenFreeMap configuration rejected: %v", err)
			}
		})
	}

	for name, env := range map[string]map[string]string{
		"missing key": {"BASEMAP_PROVIDER": "carto", "BASEMAP_STYLE": "dark-matter"},
		"unknown provider": {
			"BASEMAP_PROVIDER": "arbitrary",
			"BASEMAP_STYLE":    "dark",
		},
		"provider style mismatch": {
			"BASEMAP_PROVIDER": "carto",
			"BASEMAP_STYLE":    "dark",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateProductionServiceEnv(manifest, "chartroom", withAddresses("chartroom", env)); err == nil || !strings.Contains(err.Error(), "BASEMAP") {
				t.Fatalf("invalid basemap configuration: got %v", err)
			}
		})
	}

	if err := validateProductionServiceEnv(
		&inventory.Manifest{Profile: "dev"},
		"chartroom",
		nil,
	); err != nil {
		t.Fatalf("dev interface may use its local runtime config: %v", err)
	}
}

func TestRestrictBasemapCredentials(t *testing.T) {
	for name, tc := range map[string]struct {
		serviceID string
		provider  string
		wantKey   bool
	}{
		"carto chartroom":       {serviceID: "chartroom", provider: "carto", wantKey: true},
		"openfree chartroom":    {serviceID: "chartroom", provider: "openfreemap", wantKey: false},
		"carto foredeck":        {serviceID: "foredeck", provider: "carto", wantKey: true},
		"unrelated backend":     {serviceID: "bridge", provider: "carto", wantKey: false},
		"unconfigured frontend": {serviceID: "foredeck", provider: "", wantKey: false},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{
				"BASEMAP_PROVIDER":          tc.provider,
				"CARTO_BASEMAP_BROWSER_KEY": "synthetic-key",
			}
			restrictBasemapCredentials(tc.serviceID, env)
			_, gotKey := env["CARTO_BASEMAP_BROWSER_KEY"]
			if gotKey != tc.wantKey {
				t.Fatalf("key presence = %v, want %v", gotKey, tc.wantKey)
			}
		})
	}
}

func TestRestrictMeteringSourceIdentity(t *testing.T) {
	for _, serviceID := range []string{"purser", "periscope-query", "commodore"} {
		env := map[string]string{"METERING_SOURCE_ID": "periscope-default", "METERING_SOURCE_REGION": "eu-west"}
		restrictMeteringSourceIdentity(serviceID, env)
		if _, ok := env["METERING_SOURCE_ID"]; ok {
			t.Fatalf("%s retained METERING_SOURCE_ID", serviceID)
		}
		if _, ok := env["METERING_SOURCE_REGION"]; ok {
			t.Fatalf("%s retained METERING_SOURCE_REGION", serviceID)
		}
	}

	env := map[string]string{"METERING_SOURCE_ID": "periscope-default", "METERING_SOURCE_REGION": "eu-west"}
	restrictMeteringSourceIdentity("periscope-metering", env)
	if env["METERING_SOURCE_ID"] != "periscope-default" || env["METERING_SOURCE_REGION"] != "eu-west" {
		t.Fatalf("metering identity was removed: %#v", env)
	}
}

func TestServiceExistsTracksPreexistingStoppedServices(t *testing.T) {
	state := &detect.ServiceState{Exists: true, Running: false}
	if !serviceExists(state) {
		t.Fatal("expected existing stopped service to count as preexisting")
	}
	if serviceRunning(state) {
		t.Fatal("expected existing stopped service not to count as running")
	}
}

func (f *fakeFoghornClusterAssigner) AssignServiceToCluster(_ context.Context, req *quartermasterpb.AssignServiceToClusterRequest) error {
	f.calls = append(f.calls, req)
	if f.errFor != nil {
		if err := f.errFor[req.GetClusterId()]; err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeFoghornClusterAssigner) DrainServiceInstance(_ context.Context, req *quartermasterpb.DrainServiceInstanceRequest) (*quartermasterpb.DrainServiceInstanceResponse, error) {
	f.drains = append(f.drains, req)
	return &quartermasterpb.DrainServiceInstanceResponse{}, nil
}

func (f *fakeFoghornClusterAssigner) ListServices(_ context.Context, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServicesResponse, error) {
	return &quartermasterpb.ListServicesResponse{Services: f.services}, nil
}

func (f *fakeFoghornClusterAssigner) ListServiceInstances(_ context.Context, _, serviceID, _ string, _ *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	return &quartermasterpb.ListServiceInstancesResponse{Instances: f.instances[serviceID]}, nil
}

func fakePoolServices(names ...string) []*quartermasterpb.Service {
	services := make([]*quartermasterpb.Service, 0, len(names))
	for _, name := range names {
		services = append(services, &quartermasterpb.Service{ServiceId: name, Type: name})
	}
	return services
}

func fakeServiceInstance(id, serviceID, nodeID, status string) *quartermasterpb.ServiceInstance {
	return &quartermasterpb.ServiceInstance{
		Id:         id,
		InstanceId: id,
		ServiceId:  serviceID,
		NodeId:     &nodeID,
		Status:     status,
	}
}

func TestQuartermasterBootstrapUsesFreshContextForAliasResolution(t *testing.T) {
	raw, err := os.ReadFile("cluster_provision.go")
	if err != nil {
		t.Fatalf("read cluster_provision.go: %v", err)
	}
	src := string(raw)
	if strings.Contains(src, "resolveSystemTenantIDViaQM(bootstrapCtx") {
		t.Fatalf("system tenant alias resolution must not reuse the Ansible bootstrap timeout context")
	}
	if strings.Contains(src, "resolveClusterOwnerTenantIDs(bootstrapCtx") {
		t.Fatalf("cluster owner alias resolution must not reuse the Ansible bootstrap timeout context")
	}

	bootstrapCall := strings.Index(src, "runServiceBootstrap(bootstrapCtx")
	systemCtx := strings.Index(src, `runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "resolve system tenant", func(systemTenantCtx context.Context) error {`)
	resolveCall := strings.Index(src, "resolveSystemTenantIDViaQM(systemTenantCtx")
	meshCtx := strings.Index(src, `runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "quartermaster mesh reachability", func(meshVerifyCtx context.Context) error {`)
	ownerCtx := strings.Index(src, `runProvisionWatchedPhase(ctx, provisionInitializeStallWindow, "resolve cluster owner tenants", func(ownerResolveCtx context.Context) error {`)
	ownerCall := strings.Index(src, "resolveClusterOwnerTenantIDs(ownerResolveCtx")
	if bootstrapCall < 0 || systemCtx < 0 || resolveCall < 0 || meshCtx < 0 || ownerCtx < 0 || ownerCall < 0 {
		t.Fatalf("expected bootstrap call, fresh resolve context, and resolve call in cluster_provision.go")
	}
	if bootstrapCall >= systemCtx || systemCtx >= resolveCall || resolveCall >= meshCtx || meshCtx >= ownerCtx || ownerCtx >= ownerCall {
		t.Fatalf("fresh resolve context must be created after Quartermaster bootstrap and before alias resolution")
	}
}

func TestClusterProvisionDoesNotUseFixedWholeRunDeadline(t *testing.T) {
	raw, err := os.ReadFile("cluster_provision.go")
	if err != nil {
		t.Fatalf("read cluster_provision.go: %v", err)
	}
	if strings.Contains(string(raw), "context.WithTimeout(context.Background(), 30*time.Minute)") {
		t.Fatalf("cluster provision must not impose a fixed whole-run deadline")
	}
}

func TestFreezeProvisionReleaseManifestResolvesChannelOnce(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "channels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "channels", "stable.yaml"), []byte("platform_version: v9.8.7\nmanifest: releases/v9.8.7.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "releases", "v9.8.7.yaml"), []byte("platform_version: v9.8.7\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	manifest := &inventory.Manifest{Channel: "stable"}
	frozen, selector, version, err := freezeProvisionReleaseManifestWithFetchOptions(manifest, manifest.ResolvedChannel(), []string{repo}, gitops.FetchOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("freezeProvisionReleaseManifest: %v", err)
	}
	if selector != "stable" {
		t.Fatalf("selector=%q, want stable", selector)
	}
	if version != "v9.8.7" {
		t.Fatalf("version=%q, want v9.8.7", version)
	}
	if frozen.Channel != "v9.8.7" {
		t.Fatalf("frozen channel=%q, want v9.8.7", frozen.Channel)
	}
	if manifest.Channel != "stable" {
		t.Fatalf("original manifest channel mutated to %q", manifest.Channel)
	}
}

// `provision --version` and `release apply --version` share one selector
// resolver: a concrete version pins the manifest without consulting the
// channel, and a channel selector other than the manifest's resolves through
// that channel's release manifest.
func TestFreezeProvisionReleaseManifestHonorsVersionSelector(t *testing.T) {
	repo := t.TempDir()
	for _, dir := range []string{"channels", "releases"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"channels/stable.yaml":     "platform_version: v9.8.7\nmanifest: releases/v9.8.7.yaml\n",
		"channels/rc.yaml":         "platform_version: v9.9.0-rc1\nmanifest: releases/v9.9.0-rc1.yaml\n",
		"releases/v9.8.7.yaml":     "platform_version: v9.8.7\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n",
		"releases/v9.9.0-rc1.yaml": "platform_version: v9.9.0-rc1\nservices: []\nnative_binaries: []\ninterfaces: []\ninfrastructure: []\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := &inventory.Manifest{Channel: "stable"}

	frozen, selector, version, err := freezeProvisionReleaseManifestWithFetchOptions(manifest, "v9.8.8", nil, gitops.FetchOptions{CacheDir: t.TempDir()})
	if err != nil {
		t.Fatalf("concrete selector: %v", err)
	}
	if selector != "v9.8.8" || version != "v9.8.8" || frozen.Channel != "v9.8.8" {
		t.Fatalf("concrete selector froze selector=%q version=%q channel=%q, want v9.8.8", selector, version, frozen.Channel)
	}

	opts := gitops.FetchOptions{CacheDir: t.TempDir()}
	frozen, _, version, err = freezeProvisionReleaseManifestWithFetchOptions(manifest, "rc", []string{repo}, opts)
	if err != nil {
		t.Fatalf("rc selector: %v", err)
	}
	if version != "v9.9.0-rc1" || frozen.Channel != "v9.9.0-rc1" {
		t.Fatalf("rc selector froze version=%q channel=%q, want v9.9.0-rc1", version, frozen.Channel)
	}
	released, err := resolveConcretePlatformVersion([]string{repo}, "rc", opts)
	if err != nil || released != version {
		t.Fatalf("release resolver for rc = %q, %v; want the provision result %q", released, err, version)
	}
	if manifest.Channel != "stable" {
		t.Fatalf("original manifest channel mutated to %q", manifest.Channel)
	}
}

func TestClusterProvisionExposesVersionFlag(t *testing.T) {
	flag := newClusterProvisionCmd().Flags().Lookup("version")
	if flag == nil {
		t.Fatal("cluster provision must accept --version")
	}
	if flag.DefValue != "" {
		t.Fatalf("--version default = %q, want empty so the manifest channel applies", flag.DefValue)
	}
}

func TestBuildTaskConfigUsesFrozenReleaseVersion(t *testing.T) {
	manifest := &inventory.Manifest{
		Channel: "v9.8.7",
		Services: map[string]inventory.ServiceConfig{
			"bridge": {Enabled: true, Mode: "native", Host: "node-a"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Type:      "bridge",
		ServiceID: "bridge",
		Host:      "node-a",
	}, manifest, map[string]any{}, false, "", map[string]string{
		"TELEMETRY_TOKEN_SECRET": strings.Repeat("ab", 32),
	}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	if cfg.Version != "v9.8.7" {
		t.Fatalf("config version=%q, want frozen release version", cfg.Version)
	}
	if got := cfg.Metadata["platform_channel"]; got != "v9.8.7" {
		t.Fatalf("platform_channel=%v, want v9.8.7", got)
	}
}

func TestBuildTaskConfigDoesNotUsePlatformReleaseAsInfrastructureVersion(t *testing.T) {
	manifest := &inventory.Manifest{
		Channel: "v9.8.7",
		Infrastructure: inventory.InfrastructureConfig{
			ClickHouse: &inventory.ClickHouseConfig{
				Enabled: true,
				Mode:    "native",
				Nodes:   []inventory.ClickHouseNode{{Host: "node-a", ID: 1}},
			},
		},
	}

	cfg, err := buildTaskConfig(&orchestrator.Task{
		Type:      "clickhouse",
		ServiceID: "clickhouse",
		Host:      "node-a",
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	if cfg.Version != "stable" {
		t.Fatalf("config version=%q, want release-channel placeholder for infra role resolution", cfg.Version)
	}
	if got := cfg.Metadata["platform_channel"]; got != "v9.8.7" {
		t.Fatalf("platform_channel=%v, want v9.8.7", got)
	}
}

func TestBuildTaskConfigDoesNotUsePlatformReleaseAsObservabilityComponentVersion(t *testing.T) {
	manifest := &inventory.Manifest{
		Channel: "v9.8.7",
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Mode: "native", Host: "node-a"},
		},
	}

	cfg, err := buildTaskConfig(&orchestrator.Task{
		Type:      "vmauth",
		ServiceID: "vmauth",
		Host:      "node-a",
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	if cfg.Version != "stable" {
		t.Fatalf("config version=%q, want release-channel placeholder for observability artifact resolution", cfg.Version)
	}
	if got := cfg.Metadata["platform_channel"]; got != "v9.8.7" {
		t.Fatalf("platform_channel=%v, want v9.8.7", got)
	}
	if got := cfg.Metadata["component"]; got != "vmauth" {
		t.Fatalf("component=%v, want vmauth", got)
	}
}

func TestRunProvisionPhaseReportsOwnTimeout(t *testing.T) {
	err := runProvisionPhase(context.Background(), time.Millisecond, "provision", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "provision timed out after") {
		t.Fatalf("expected phase timeout error, got %v", err)
	}
}

// A role phase keeps running past its stall window while the role prints output, and a silent role is cancelled
// with an error naming the phase and its last output line.
func TestRunProvisionWatchedPhaseBoundsSilenceNotDuration(t *testing.T) {
	err := runProvisionWatchedPhase(context.Background(), 60*time.Millisecond, "provision", func(ctx context.Context) error {
		out := watchdog.WriterFrom(ctx)
		for i := 0; i < 40; i++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(out, "TASK [install %d]\n", i)
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("role printing output every 5ms for 200ms under a 60ms stall window failed: %v", err)
	}

	err = runProvisionWatchedPhase(context.Background(), 60*time.Millisecond, "provision", func(ctx context.Context) error {
		fmt.Fprintln(watchdog.WriterFrom(ctx), "TASK [download archive]")
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil || !strings.Contains(err.Error(), "provision stalled") || !strings.Contains(err.Error(), "TASK [download archive]") {
		t.Fatalf("silent role phase error = %v, want a stall naming the phase and its last output", err)
	}
}

func TestRunProvisionPhaseReportsParentInterruption(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-parent.Done()

	err := runProvisionPhase(parent, time.Hour, "provision", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err == nil {
		t.Fatal("expected parent interruption error")
	}
	if !strings.Contains(err.Error(), "provision interrupted by parent context") {
		t.Fatalf("expected parent interruption error, got %v", err)
	}
	if strings.Contains(err.Error(), "timed out after 1h0m0s") {
		t.Fatalf("parent interruption must not be reported as the phase timeout: %v", err)
	}
}

func TestPostgresInstanceBatchDoesNotInitializeYugabytePrimaryEarly(t *testing.T) {
	manifest := &inventory.Manifest{
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Engine: "yugabyte"},
		},
	}
	batch := []*orchestrator.Task{{Type: "postgres", InstanceID: "support"}}
	if shouldInitializePrimaryPostgresAfterBatch(manifest, batch, nil) {
		t.Fatal("standalone PostgreSQL instance batch must not initialize the Yugabyte primary")
	}

	manifest.Infrastructure.Postgres.Engine = "postgres"
	if !shouldInitializePrimaryPostgresAfterBatch(manifest, batch, nil) {
		t.Fatal("final vanilla PostgreSQL batch should initialize the primary")
	}
}

func newTestCommandWithOutput(out *bytes.Buffer) *cobra.Command {
	cmd := &cobra.Command{Use: "test"}
	cmd.SetOut(out)
	cmd.SetErr(out)
	return cmd
}

type fakePublicServiceRegistrar struct {
	reqs []*quartermasterpb.BootstrapServiceRequest
}

func (f *fakePublicServiceRegistrar) BootstrapService(_ context.Context, req *quartermasterpb.BootstrapServiceRequest) (*quartermasterpb.BootstrapServiceResponse, error) {
	f.reqs = append(f.reqs, req)
	return &quartermasterpb.BootstrapServiceResponse{}, nil
}

type fakeIngressDesiredStateRegistrar struct {
	tlsBundles []*quartermasterpb.TLSBundle
	sites      []*quartermasterpb.IngressSite
}

func (f *fakeIngressDesiredStateRegistrar) UpsertTLSBundle(_ context.Context, bundle *quartermasterpb.TLSBundle) (*quartermasterpb.TLSBundleResponse, error) {
	f.tlsBundles = append(f.tlsBundles, bundle)
	return &quartermasterpb.TLSBundleResponse{Bundle: bundle}, nil
}

func (f *fakeIngressDesiredStateRegistrar) UpsertIngressSite(_ context.Context, site *quartermasterpb.IngressSite) (*quartermasterpb.IngressSiteResponse, error) {
	f.sites = append(f.sites, site)
	return &quartermasterpb.IngressSiteResponse{Site: site}, nil
}

func TestBootstrapInternalCertSANsIncludeHostInternalName(t *testing.T) {
	dnsNames, _ := bootstrapInternalCertSANs("decklog", "media-eu-1", "frameworks.network", inventory.Host{Name: "regional-eu-1"})
	for _, want := range []string{"decklog", "decklog.internal", "regional-eu-1.internal", "decklog.media-eu-1.frameworks.network"} {
		if !slices.Contains(dnsNames, want) {
			t.Fatalf("expected SAN %q in %v", want, dnsNames)
		}
	}
}

// A peer authenticates a caller by the node and service its leaf names, so the
// bootstrap leaf the CLI issues before Navigator takes over must carry the same
// identity URI and client-auth usage a Navigator-issued leaf does.
func TestBuildTaskConfigBootstrapLeafCarriesServiceIdentity(t *testing.T) {
	_, _, interCert, interKey := genTestInternalCA(t)
	pki := &internalPKIBootstrap{CABundlePEM: "bundle", intermediateCert: interCert, intermediateKey: interKey}
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts:      map[string]inventory.Host{"regional-eu-1": {}},
		Services: map[string]inventory.ServiceConfig{
			"navigator": {Enabled: true, Host: "central-eu-1"},
			"foghorn":   {Enabled: true, Host: "regional-eu-1", Cluster: "media-eu-1"},
		},
	}
	task := &orchestrator.Task{
		Name: "foghorn@regional-eu-1", Type: "foghorn", ServiceID: "foghorn",
		Host: "regional-eu-1", ClusterID: "media-eu-1", Phase: orchestrator.PhaseInfrastructure,
	}
	config, err := buildTaskConfig(task, manifest, map[string]any{"internal_pki_bootstrap": pki}, false, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	certPEM, _ := config.Metadata["internal_tls_cert_pem"].(string)
	leaf, err := parseCertificatePEM(certPEM)
	if err != nil {
		t.Fatalf("parse bootstrap leaf: %v", err)
	}
	identity, err := grpcutil.ParseServiceIdentity(leaf)
	if err != nil {
		t.Fatalf("bootstrap leaf service identity: %v (URIs %v)", err, leaf.URIs)
	}
	if identity.NodeID != "regional-eu-1" || identity.ServiceType != "foghorn" {
		t.Fatalf("bootstrap leaf identity = %+v, want node regional-eu-1 service foghorn", identity)
	}
	if !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) || !slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		t.Fatalf("bootstrap leaf ext key usage = %v, want server and client auth", leaf.ExtKeyUsage)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientAssignsMediaClusters(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Type: "edge", Roles: []string{"media"}, Default: true},
			"core-central-primary":  {Type: "central"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn":          {Enabled: true, Host: "core-1"},
			"chandler":         {Enabled: true, Host: "core-1"},
			"livepeer-gateway": {Enabled: true, Host: "core-1"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "core-1"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn", "chandler", "livepeer-gateway", "vmauth"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn":          {fakeServiceInstance("foghorn-core-1", "foghorn", "core-1", "running")},
			"chandler":         {fakeServiceInstance("chandler-core-1", "chandler", "core-1", "running")},
			"livepeer-gateway": {fakeServiceInstance("gateway-core-1", "livepeer-gateway", "core-1", "running")},
			"vmauth":           {fakeServiceInstance("vmauth-core-1", "vmauth", "core-1", "running")},
		},
	}

	var out bytes.Buffer
	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &out, manifest, assigner); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	// One assignment per cluster-backed public service, each targeting the
	// default media cluster.
	if len(assigner.calls) != 4 {
		t.Fatalf("expected 4 assignment calls, got %d (%v)", len(assigner.calls), assigner.calls)
	}
	for _, call := range assigner.calls {
		if call.GetClusterId() != "media-central-primary" {
			t.Fatalf("expected media-central-primary assignment, got %q", call.GetClusterId())
		}
		if call.GetCount() != 0 {
			t.Fatalf("manifest reconciliation must assign explicit instances, got count=%d", call.GetCount())
		}
		if len(call.GetInstanceIds()) != 1 {
			t.Fatalf("expected one explicit instance id, got %v", call.GetInstanceIds())
		}
	}
	if len(assigner.drains) != 4 {
		t.Fatalf("expected existing assignments to be cleared first, got %d drains", len(assigner.drains))
	}

	output := out.String()
	if !strings.Contains(output, "Reconciling service-cluster assignments") {
		t.Fatalf("expected reconciliation banner in output, got %q", output)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientAssignsDeclaredPoolInstances(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"gateway-1": {ExternalIP: "203.0.113.10"},
			"gateway-2": {ExternalIP: "203.0.113.11"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-free-eu": {Type: "edge", Roles: []string{"media"}},
			"media-paid-eu": {Type: "edge", Roles: []string{"media"}},
			"core-eu":       {Type: "central"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled:  true,
				Hosts:    []string{"gateway-1", "gateway-2"},
				Clusters: []string{"media-free-eu", "media-paid-eu"},
			},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn", "chandler", "livepeer-gateway"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"livepeer-gateway": {
				fakeServiceInstance("gateway-inst-1", "livepeer-gateway", "gateway-1", "running"),
				fakeServiceInstance("gateway-inst-2", "livepeer-gateway", "gateway-2", "running"),
				fakeServiceInstance("old-gateway", "livepeer-gateway", "old-host", "running"),
			},
		},
	}

	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if len(assigner.drains) != 2 {
		t.Fatalf("expected manifest-owned gateway assignments to be cleared, got %d drains", len(assigner.drains))
	}
	for _, drain := range assigner.drains {
		if drain.GetInstanceId() == "old-gateway" {
			t.Fatalf("must not drain service assignments outside the active manifest hosts: %+v", assigner.drains)
		}
	}
	if len(assigner.calls) != 2 {
		t.Fatalf("expected one assignment call per logical cluster, got %d", len(assigner.calls))
	}
	for _, call := range assigner.calls {
		if call.GetCount() != 0 {
			t.Fatalf("manifest reconciliation must not use Count; got %d", call.GetCount())
		}
		gotIDs := strings.Join(call.GetInstanceIds(), ",")
		if gotIDs != "gateway-inst-1,gateway-inst-2" {
			t.Fatalf("assigned ids = %q, want declared gateway hosts only", gotIDs)
		}
	}
}

func TestReconcileServiceClusterAssignmentsWithClientScopesVMAUTHByTargetRegion(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "prod",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "203.0.113.10", Cluster: "regional-eu-primary"},
			"regional-eu-2": {ExternalIP: "203.0.113.11", Cluster: "regional-eu-primary"},
			"regional-eu-3": {ExternalIP: "203.0.113.12", Cluster: "regional-eu-primary"},
			"regional-us-1": {ExternalIP: "203.0.113.20", Cluster: "regional-us-primary"},
			"regional-us-2": {ExternalIP: "203.0.113.21", Cluster: "regional-us-primary"},
			"regional-us-3": {ExternalIP: "203.0.113.22", Cluster: "regional-us-primary"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"regional-eu-primary": {Type: "central", Region: "eu-west"},
			"regional-us-primary": {Type: "central", Region: "us-east"},
			"media-eu-1":          {Type: "edge", Region: "eu-west", Roles: []string{"media"}},
			"media-us-1":          {Type: "edge", Region: "us-east", Roles: []string{"media"}},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {
				Enabled: true,
				Hosts: []string{
					"regional-eu-1", "regional-eu-2", "regional-eu-3",
					"regional-us-1", "regional-us-2", "regional-us-3",
				},
				Clusters: []string{"media-eu-1", "media-us-1"},
			},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("vmauth"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"vmauth": {
				fakeServiceInstance("vmauth-eu-1", "vmauth", "regional-eu-1", "running"),
				fakeServiceInstance("vmauth-eu-2", "vmauth", "regional-eu-2", "running"),
				fakeServiceInstance("vmauth-eu-3", "vmauth", "regional-eu-3", "running"),
				fakeServiceInstance("vmauth-us-1", "vmauth", "regional-us-1", "running"),
				fakeServiceInstance("vmauth-us-2", "vmauth", "regional-us-2", "running"),
				fakeServiceInstance("vmauth-us-3", "vmauth", "regional-us-3", "running"),
			},
		},
	}

	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if len(assigner.calls) != 2 {
		t.Fatalf("expected one vmauth assignment per media cluster, got %d", len(assigner.calls))
	}
	got := map[string]string{}
	for _, call := range assigner.calls {
		got[call.GetClusterId()] = strings.Join(call.GetInstanceIds(), ",")
	}
	if got["media-eu-1"] != "vmauth-eu-1,vmauth-eu-2,vmauth-eu-3" {
		t.Fatalf("media-eu-1 assigned ids = %q", got["media-eu-1"])
	}
	if got["media-us-1"] != "vmauth-us-1,vmauth-us-2,vmauth-us-3" {
		t.Fatalf("media-us-1 assigned ids = %q", got["media-us-1"])
	}
}

func TestReconcileServiceClusterAssignmentsWithClientAssignsAliasedPoolInstances(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "203.0.113.10"},
			"regional-us-1": {ExternalIP: "203.0.113.11"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-eu-1": {Type: "edge", Roles: []string{"media"}},
			"media-us-1": {Type: "edge", Roles: []string{"media"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {
				Enabled: true,
				Deploy:  "foghorn",
				Host:    "regional-eu-1",
				Cluster: "media-eu-1",
			},
			"foghorn-us": {
				Enabled: true,
				Deploy:  "foghorn",
				Host:    "regional-us-1",
				Cluster: "media-us-1",
			},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn": {
				fakeServiceInstance("foghorn-eu", "foghorn", "regional-eu-1", "running"),
				fakeServiceInstance("foghorn-us", "foghorn", "regional-us-1", "running"),
			},
		},
	}

	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if len(assigner.calls) != 2 {
		t.Fatalf("expected one assignment per alias cluster, got %d", len(assigner.calls))
	}
	got := map[string]string{}
	for _, call := range assigner.calls {
		got[call.GetClusterId()] = strings.Join(call.GetInstanceIds(), ",")
	}
	if got["media-eu-1"] != "foghorn-eu" || got["media-us-1"] != "foghorn-us" {
		t.Fatalf("assignments = %+v, want eu/us split", got)
	}
	if len(assigner.drains) != 2 {
		t.Fatalf("expected existing assignments to be cleared once per manifest instance, got %+v", assigner.drains)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientDrainsRemovedService(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: false},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn": {fakeServiceInstance("stale-foghorn", "foghorn", "core-1", "running")},
		},
	}

	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "stale-foghorn" {
		t.Fatalf("expected stale service assignment drain, got %+v", assigner.drains)
	}
	if len(assigner.calls) != 0 {
		t.Fatalf("disabled service must not be assigned, got %+v", assigner.calls)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientDefersMissingFutureService(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Type: "edge", Roles: []string{"media"}, Default: true},
		},
		Services: map[string]inventory.ServiceConfig{
			"chandler": {Enabled: true, Host: "core-1"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "core-1"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("chandler"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"chandler": {fakeServiceInstance("chandler-core-1", "chandler", "core-1", "running")},
		},
	}

	if err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner, "chandler"); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if len(assigner.calls) != 1 || assigner.calls[0].GetServiceType() != "chandler" {
		t.Fatalf("expected chandler-only assignment while vmauth has not registered yet, got %+v", assigner.calls)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientRequiresCurrentBatchService(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "core-1"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("chandler"),
	}

	err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner, "vmauth")
	if err == nil || !strings.Contains(err.Error(), "vmauth service is enabled but missing from Quartermaster service catalog") {
		t.Fatalf("expected missing vmauth catalog error, got %v", err)
	}
}

func TestMaybeReconcileBatchServiceClusterAssignmentsDefersVMAUTH(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := maybeReconcileBatchServiceClusterAssignments(
		context.Background(),
		cmd,
		[]*orchestrator.Task{{Type: "vmauth", ServiceID: "vmauth"}},
		&inventory.Manifest{},
		map[string]any{},
		nil,
	)
	if err != nil {
		t.Fatalf("maybeReconcileBatchServiceClusterAssignments returned error: %v", err)
	}
	if strings.Contains(out.String(), "Reconciling service-cluster assignments") {
		t.Fatalf("vmauth batch assignment must be deferred to finalization, got output %q", out.String())
	}
}

func TestProvisionDoesNotRollbackOnServiceClusterReconciliationFailure(t *testing.T) {
	raw, err := os.ReadFile("cluster_provision.go")
	if err != nil {
		t.Fatalf("read cluster_provision.go: %v", err)
	}
	src := string(raw)
	failure := `ux.Fail(cmd.OutOrStdout(), fmt.Sprintf("Service-cluster reconciliation failed: %v", err))`
	idx := strings.Index(src, failure)
	if idx < 0 {
		t.Fatalf("missing service-cluster reconciliation failure handling")
	}
	block := src[idx:min(idx+350, len(src))]
	if strings.Contains(block, "rollbackProvisionedTasks") {
		t.Fatalf("service-cluster reconciliation failure must not rollback provisioned services; block:\n%s", block)
	}
	if !strings.Contains(block, "cluster control-plane reconcile --domain assignments") {
		t.Fatalf("service-cluster reconciliation failure should point at control-plane assignment reconciliation; block:\n%s", block)
	}
}

func TestRollbackPreservesPersistentServicesByDefault(t *testing.T) {
	var out bytes.Buffer
	cmd := newTestCommandWithOutput(&out)
	rollbackProvisionedTasks(context.Background(), cmd, nil, []provisionedTask{
		{task: &orchestrator.Task{Name: "redis-foghorn", Type: "redis", Phase: orchestrator.PhaseInfrastructure}},
		{task: &orchestrator.Task{Name: "nginx@regional-us-1", Type: "nginx", Phase: orchestrator.PhaseInterfaces}},
		{task: &orchestrator.Task{Name: "vmauth@regional-us-1", Type: "vmauth", Phase: orchestrator.PhaseInterfaces}},
	})

	got := out.String()
	if !strings.Contains(got, "Preserving 3 service(s) not marked rollback-safe") {
		t.Fatalf("expected persistent services to be preserved, got %q", got)
	}
	if strings.Contains(got, "Stopping redis") || strings.Contains(got, "Stopping nginx") || strings.Contains(got, "Stopping vmauth") {
		t.Fatalf("persistent services must not be stopped by automatic rollback, got %q", got)
	}
}

func TestAutomaticRollbackRequiresExplicitOptIn(t *testing.T) {
	if automaticRollbackAllowed(&orchestrator.Task{Metadata: map[string]any{}}) {
		t.Fatal("task without rollback_safe metadata must not be rollback-safe")
	}
	if !automaticRollbackAllowed(&orchestrator.Task{Metadata: map[string]any{"rollback_safe": true}}) {
		t.Fatal("task with rollback_safe=true should be rollback-safe")
	}
}

func TestProvisionRollbackIsCurrentBatchScoped(t *testing.T) {
	raw, err := os.ReadFile("cluster_provision.go")
	if err != nil {
		t.Fatalf("read cluster_provision.go: %v", err)
	}
	src := string(raw)
	if strings.Contains(src, "var completed []provisionedTask") || strings.Contains(src, "completed = append") {
		t.Fatalf("provision rollback must not maintain a run-wide completed task list")
	}
	if !strings.Contains(src, "batchCompleted = append") {
		t.Fatalf("provision rollback should track only the current batch")
	}
}

func TestReconcileRemovedServicePlacementsKeepsAliasedPoolHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-eu-1":  {ExternalIP: "203.0.113.10"},
			"regional-eu-1": {ExternalIP: "203.0.113.11"},
			"regional-us-1": {ExternalIP: "203.0.113.12"},
		},
		Services: map[string]inventory.ServiceConfig{
			"chandler-eu": {
				Enabled: true,
				Deploy:  "chandler",
				Host:    "regional-eu-1",
				Cluster: "media-eu-1",
			},
			"chandler-us": {
				Enabled: true,
				Deploy:  "chandler",
				Host:    "regional-us-1",
				Cluster: "media-us-1",
			},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("chandler"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"chandler": {
				fakeServiceInstance("chandler-central", "chandler", "central-eu-1", "running"),
				fakeServiceInstance("chandler-eu", "chandler", "regional-eu-1", "running"),
				fakeServiceInstance("chandler-us", "chandler", "regional-us-1", "running"),
			},
		},
	}

	var cleaned []string
	cleanup := func(_ context.Context, placement removedServicePlacement) error {
		cleaned = append(cleaned, placement.serviceName+"@"+placement.nodeID)
		return nil
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseApplications, assigner, cleanup); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if got := strings.Join(cleaned, ","); got != "chandler@central-eu-1" {
		t.Fatalf("cleanup targets = %q, want stale central chandler only", got)
	}
	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "chandler-central" {
		t.Fatalf("expected stale chandler assignment drain, got %+v", assigner.drains)
	}
}

func TestReconcileServiceClusterAssignmentsWithClientDoesNotDrainBeforeValidation(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
			"core-2": {ExternalIP: "203.0.113.11"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Type: "edge", Roles: []string{"media"}, Default: true},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn":  {Enabled: true, Host: "core-1"},
			"chandler": {Enabled: true, Host: "core-2"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn", "chandler"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn":  {fakeServiceInstance("foghorn-core-1", "foghorn", "core-1", "running")},
			"chandler": {fakeServiceInstance("chandler-core-1", "chandler", "core-1", "running")},
		},
	}

	err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner)
	if err == nil {
		t.Fatal("expected missing chandler host validation error")
	}
	if len(assigner.drains) != 0 {
		t.Fatalf("validation failure must not mutate existing assignments, got drains %+v", assigner.drains)
	}
	if len(assigner.calls) != 0 {
		t.Fatalf("validation failure must not assign instances, got calls %+v", assigner.calls)
	}
}

func TestReconcileRemovedServicePlacementsCleansStaleGatewayHost(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-eu-1":  {ExternalIP: "203.0.113.10"},
			"regional-eu-1": {ExternalIP: "203.0.113.11"},
			"regional-us-1": {ExternalIP: "203.0.113.12"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Hosts:   []string{"regional-eu-1", "regional-us-1"},
			},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("livepeer-gateway"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"livepeer-gateway": {
				fakeServiceInstance("gateway-central", "livepeer-gateway", "central-eu-1", "running"),
				fakeServiceInstance("gateway-eu", "livepeer-gateway", "regional-eu-1", "running"),
				fakeServiceInstance("gateway-us", "livepeer-gateway", "regional-us-1", "running"),
			},
		},
	}

	var cleaned []string
	cleanup := func(_ context.Context, placement removedServicePlacement) error {
		cleaned = append(cleaned, placement.serviceName+"@"+placement.nodeID)
		return nil
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseApplications, assigner, cleanup); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if got := strings.Join(cleaned, ","); got != "livepeer-gateway@central-eu-1" {
		t.Fatalf("cleanup targets = %q, want stale central gateway only", got)
	}
	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "gateway-central" {
		t.Fatalf("expected stale gateway assignment drain, got %+v", assigner.drains)
	}
}

func TestReconcileRemovedServicePlacementsDisabledServiceCleansAllInstances(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: false},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn": {fakeServiceInstance("foghorn-core-1", "foghorn", "core-1", "running")},
		},
	}

	var cleaned []string
	cleanup := func(_ context.Context, placement removedServicePlacement) error {
		cleaned = append(cleaned, placement.serviceName+"@"+placement.nodeID)
		return nil
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseApplications, assigner, cleanup); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if got := strings.Join(cleaned, ","); got != "foghorn@core-1" {
		t.Fatalf("cleanup targets = %q, want disabled foghorn", got)
	}
	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "foghorn-core-1" {
		t.Fatalf("expected disabled service assignment drain, got %+v", assigner.drains)
	}
}

func TestReconcileRemovedServicePlacementsCleansDeletedServiceOnKnownHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Services: map[string]inventory.ServiceConfig{},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("livepeer-gateway"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"livepeer-gateway": {
				fakeServiceInstance("gateway-core-1", "livepeer-gateway", "core-1", "running"),
				fakeServiceInstance("gateway-other-cluster", "livepeer-gateway", "other-core-1", "running"),
			},
		},
	}

	var cleaned []string
	cleanup := func(_ context.Context, placement removedServicePlacement) error {
		cleaned = append(cleaned, placement.serviceName+"@"+placement.nodeID+":"+strings.Join(placement.cleanupModes, "+"))
		return nil
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseApplications, assigner, cleanup); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if got := strings.Join(cleaned, ","); got != "livepeer-gateway@core-1:native+docker" {
		t.Fatalf("cleanup targets = %q, want deleted gateway on known host only", got)
	}
	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "gateway-core-1" {
		t.Fatalf("expected deleted service assignment drain on known host, got %+v", assigner.drains)
	}
}

func TestReconcileRemovedServicePlacementsSkipsUnknownHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "203.0.113.11"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {Enabled: true, Hosts: []string{"regional-eu-1"}},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("livepeer-gateway"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"livepeer-gateway": {
				fakeServiceInstance("gateway-missing", "livepeer-gateway", "central-eu-1", "running"),
			},
		},
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseApplications, assigner, func(context.Context, removedServicePlacement) error {
		t.Fatal("cleanup must not run for an unknown host")
		return nil
	}); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if len(assigner.drains) != 0 {
		t.Fatalf("unknown hosts must not drain, got %+v", assigner.drains)
	}
}

func TestReconcileRemovedServicePlacementsSkipsNonDeployableRegistryServices(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-eu-1":  {ExternalIP: "203.0.113.10"},
			"regional-eu-1": {ExternalIP: "203.0.113.11"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {Enabled: true, Hosts: []string{"regional-eu-1"}},
		},
		Observability: map[string]inventory.ServiceConfig{
			"telemetry": {Enabled: true, Host: "central-eu-1"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("livepeer-gateway", "telemetry"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"livepeer-gateway": {
				fakeServiceInstance("gateway-central", "livepeer-gateway", "central-eu-1", "running"),
			},
			"telemetry": {
				fakeServiceInstance("telemetry-central", "telemetry", "central-eu-1", "running"),
			},
		},
	}

	var cleaned []string
	cleanup := func(_ context.Context, placement removedServicePlacement) error {
		cleaned = append(cleaned, placement.serviceName+"@"+placement.nodeID)
		return nil
	}

	if err := reconcileRemovedServicePlacementsWithClient(context.Background(), &bytes.Buffer{}, manifest, orchestrator.PhaseAll, assigner, cleanup); err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	if got := strings.Join(cleaned, ","); got != "livepeer-gateway@central-eu-1" {
		t.Fatalf("cleanup targets = %q, want stale deployable gateway only", got)
	}
	if len(assigner.drains) != 1 || assigner.drains[0].GetInstanceId() != "gateway-central" {
		t.Fatalf("expected stale gateway assignment drain only, got %+v", assigner.drains)
	}
}

func TestWriteRemovedServicePlacementDryRunPlanShowsCleanupActions(t *testing.T) {
	placements := []removedServicePlacement{
		{
			serviceName:  "livepeer-gateway",
			nodeID:       "central-eu-1",
			cleanupModes: []string{"native", "docker"},
		},
		{
			serviceName:  "metabase",
			nodeID:       "core-1",
			cleanupModes: []string{"docker"},
		},
	}

	var out bytes.Buffer
	writeRemovedServicePlacementDryRunPlan(&out, placements)

	got := out.String()
	for _, want := range []string{
		"Removed service cleanup plan:",
		"livepeer-gateway on central-eu-1: would drain pool assignment and cleanup (native+docker)",
		"metabase on core-1: would cleanup (docker)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("dry-run cleanup plan missing %q in:\n%s", want, got)
		}
	}
}

func TestReconcileServiceClusterAssignmentsWithClientReturnsClusterError(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"core-central-primary":  {Type: "central"},
			"media-central-primary": {Type: "edge", Roles: []string{"media"}, Default: true},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "core-1"},
		},
	}
	assigner := &fakeFoghornClusterAssigner{
		services: fakePoolServices("foghorn"),
		instances: map[string][]*quartermasterpb.ServiceInstance{
			"foghorn": {fakeServiceInstance("foghorn-core-1", "foghorn", "core-1", "running")},
		},
		errFor: map[string]error{
			"media-central-primary": errors.New("no running foghorn"),
		},
	}

	err := reconcileServiceClusterAssignmentsWithClient(context.Background(), &bytes.Buffer{}, manifest, assigner)
	if err == nil {
		t.Fatal("expected reconciliation error")
	}
	if !strings.Contains(err.Error(), "media-central-primary") {
		t.Fatalf("expected cluster id in error, got %v", err)
	}
}

func TestMaybeReconcileBatchServiceClusterAssignmentsSkipsUnrelatedBatch(t *testing.T) {
	var out bytes.Buffer
	cmd := newTestCommandWithOutput(&out)
	manifest := &inventory.Manifest{
		Profile: "dev",
		Clusters: map[string]inventory.ClusterConfig{
			"core-central-primary": {},
		},
	}
	batch := []*orchestrator.Task{
		{Name: "bridge@core-1", Type: "bridge", ServiceID: "bridge", InstanceID: "core-1", Host: "core-1"},
	}

	if err := maybeReconcileBatchServiceClusterAssignments(context.Background(), cmd, batch, manifest, map[string]any{}, nil); err != nil {
		t.Fatalf("expected no error for unrelated batch, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no reconciliation output, got %q", out.String())
	}
}

func TestMaybeReconcileBatchServiceClusterAssignmentsRequiresQuartermasterRuntimeData(t *testing.T) {
	var out bytes.Buffer
	cmd := newTestCommandWithOutput(&out)
	manifest := &inventory.Manifest{
		Profile: "dev",
		Clusters: map[string]inventory.ClusterConfig{
			"core-central-primary": {},
		},
	}
	batch := []*orchestrator.Task{
		{Name: "foghorn@core-1", Type: "foghorn", ServiceID: "foghorn", InstanceID: "core-1", Host: "core-1"},
	}

	err := maybeReconcileBatchServiceClusterAssignments(context.Background(), cmd, batch, manifest, map[string]any{}, nil)
	if err == nil {
		t.Fatal("expected missing runtime data error")
	}
	if !strings.Contains(err.Error(), "missing Quartermaster connection info") {
		t.Fatalf("expected Quartermaster runtime data error, got %v", err)
	}
}

func TestPublicServiceTypeIncludesLivepeerGateway(t *testing.T) {
	serviceType, ok := publicServiceType("livepeer-gateway")
	if !ok {
		t.Fatal("expected livepeer-gateway to be registered as a public service")
	}
	if serviceType != "livepeer-gateway" {
		t.Fatalf("expected livepeer-gateway service type, got %q", serviceType)
	}
}

func TestPublicServiceTypeIncludesChandler(t *testing.T) {
	serviceType, ok := publicServiceType("chandler")
	if !ok {
		t.Fatal("expected chandler to be registered as a public service")
	}
	if serviceType != "chandler" {
		t.Fatalf("expected chandler service type, got %q", serviceType)
	}
}

func TestProxyRouteServiceNamesIncludeDefaultCloudflareProxyServices(t *testing.T) {
	for _, service := range []string{
		"bridge",
		"chandler",
		"chartroom",
		"chatwoot",
		"foredeck",
		"grafana",
		"listmonk",
		"livepeer-gateway",
		"logbook",
		"metabase",
		"steward",
	} {
		if _, ok := proxyRouteServiceNames[service]; !ok {
			t.Fatalf("expected %s to be eligible for local reverse proxy routing", service)
		}
	}
}

func TestAutoIngressDomainsUsesClusterScopedDomainForChandler(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
	}

	domains, bundleID := autoIngressDomains("chandler", manifest, "media-central-primary")
	if len(domains) != 1 || domains[0] != "chandler.media-central-primary.frameworks.network" {
		t.Fatalf("expected cluster-scoped Chandler ingress domain, got %v", domains)
	}
	if bundleID != "wildcard-media-central-primary-frameworks-network" {
		t.Fatalf("expected cluster wildcard bundle id, got %q", bundleID)
	}
}

func TestValidateIngressBundleIDsRejectsUnsafeBundle(t *testing.T) {
	manifest := &inventory.Manifest{
		TLSBundles: map[string]inventory.TLSBundleConfig{
			"../../../etc/passwd": {Domains: []string{"x"}},
		},
	}
	err := validateIngressBundleIDs(manifest)
	if err == nil {
		t.Fatal("expected error on unsafe TLSBundle id")
	}
	if !strings.Contains(err.Error(), "tls_bundles") {
		t.Fatalf("error should name the offending key, got %v", err)
	}
}

func TestValidateIngressBundleIDsRejectsUnsafeIngressSiteRef(t *testing.T) {
	manifest := &inventory.Manifest{
		IngressSites: map[string]inventory.IngressSiteConfig{
			"bad": {TLSBundleID: "Has Space"},
		},
	}
	err := validateIngressBundleIDs(manifest)
	if err == nil {
		t.Fatal("expected error on unsafe IngressSite tls_bundle_id")
	}
	if !strings.Contains(err.Error(), "ingress_sites") {
		t.Fatalf("error should name the offending key, got %v", err)
	}
}

func TestValidateIngressBundleIDsAcceptsCanonical(t *testing.T) {
	manifest := &inventory.Manifest{
		TLSBundles: map[string]inventory.TLSBundleConfig{
			"wildcard-frameworks-network": {Domains: []string{"*.frameworks.network"}},
		},
		IngressSites: map[string]inventory.IngressSiteConfig{
			"bridge-graphql": {TLSBundleID: "wildcard-frameworks-network"},
			"http-only":      {}, // no bundle id is fine
		},
	}
	if err := validateIngressBundleIDs(manifest); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTLSBundleIDIsAlwaysSafe(t *testing.T) {
	// All root_domain inputs that the inventory layer accepts must produce
	// bundle ids ingress.IsValidBundleID accepts, otherwise an uppercase or
	// dotted-only domain would generate ids Privateer later rejects.
	cases := []struct {
		kind, root string
		want       string
	}{
		{"wildcard", "frameworks.network", "wildcard-frameworks-network"},
		{"wildcard", "Frameworks.Network", "wildcard-frameworks-network"},
		{"apex", "EXAMPLE.COM", "apex-example-com"},
		{"wildcard", "core-central-primary.frameworks.network", "wildcard-core-central-primary-frameworks-network"},
	}
	for _, tc := range cases {
		got := clusterderive.TLSBundleID(tc.kind, tc.root)
		if got != tc.want {
			t.Errorf("clusterderive.TLSBundleID(%q,%q) = %q, want %q", tc.kind, tc.root, got, tc.want)
		}
		if !ingress.IsValidBundleID(got) {
			t.Errorf("clusterderive.TLSBundleID(%q,%q) = %q is not a valid bundle id", tc.kind, tc.root, got)
		}
	}
}

func TestFilterProvisionPlanSelectsAliasesWithoutDependencies(t *testing.T) {
	navigator := orchestrator.NewServiceTask("navigator", "navigator", "", "core", orchestrator.PhaseApplications)
	foghorn := orchestrator.NewServiceTask("foghorn", "foghorn-eu", "eu-1", "eu-1", orchestrator.PhaseApplications)
	chandler := orchestrator.NewServiceTask("chandler", "chandler-eu", "eu-1", "eu-1", orchestrator.PhaseApplications)
	chandler.DependsOn = []string{foghorn.Name}
	plan := &orchestrator.ExecutionPlan{
		Batches:  [][]*orchestrator.Task{{navigator}, {foghorn}, {chandler}},
		AllTasks: []*orchestrator.Task{navigator, foghorn, chandler},
	}

	filtered, err := filterProvisionPlan(plan, []string{"chandler-eu"})
	if err != nil {
		t.Fatalf("filter plan: %v", err)
	}
	if len(filtered.Batches) != 1 || len(filtered.AllTasks) != 1 || filtered.AllTasks[0] != chandler {
		t.Fatalf("filtered plan = %+v", filtered)
	}
}

func TestFilterProvisionPlanRejectsUnknownService(t *testing.T) {
	plan := &orchestrator.ExecutionPlan{AllTasks: []*orchestrator.Task{
		orchestrator.NewServiceTask("navigator", "navigator", "", "core", orchestrator.PhaseApplications),
	}}
	if _, err := filterProvisionPlan(plan, []string{"missing"}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing service error, got %v", err)
	}
}

func TestApplyProxySiteIngressTLSDefaultsSafeID(t *testing.T) {
	site := map[string]any{}
	applyProxySiteIngressTLSDefaults(site, "wildcard-frameworks-network")
	if site["tls_mode"] != "files" {
		t.Errorf("tls_mode = %v, want files", site["tls_mode"])
	}
	if site["tls_cert_path"] != "/etc/frameworks/ingress/tls/wildcard-frameworks-network/tls.crt" {
		t.Errorf("tls_cert_path = %v", site["tls_cert_path"])
	}
	if site["tls_key_path"] != "/etc/frameworks/ingress/tls/wildcard-frameworks-network/tls.key" {
		t.Errorf("tls_key_path = %v", site["tls_key_path"])
	}
}

func TestApplyProxySiteIngressTLSDefaultsRejectsUnsafeID(t *testing.T) {
	for _, bad := range []string{"", "../../../etc/passwd", "has/slash", "has space", "Wildcard"} {
		site := map[string]any{}
		applyProxySiteIngressTLSDefaults(site, bad)
		if len(site) != 0 {
			t.Errorf("unsafe id %q populated site %+v; expected no defaults", bad, site)
		}
	}
}

func TestServiceRegistrationMetadataUsesResolvedGatewayWallet(t *testing.T) {
	envFile := writeTestEnvFile(t, "LIVEPEER_ETH_ACCT_ADDR=0xabc123\n")

	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Hosts: map[string]inventory.Host{
			"central-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-central-primary": {Name: "Media Central Primary"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Host:    "central-eu-1",
				Mode:    "native",
			},
		},
	}

	metadata, err := serviceRegistrationMetadata("livepeer-gateway", "central-eu-1", "media-central-primary", manifest, gatewayRuntimeData(), "", testLoadSharedEnv(t, manifest), nil)
	if err != nil {
		t.Fatalf("serviceRegistrationMetadata returned error: %v", err)
	}
	if metadata[servicedefs.LivepeerGatewayMetadataWalletAddress] != "0xabc123" {
		t.Fatalf("expected wallet metadata from resolved env, got %v", metadata)
	}
	if _, ok := metadata[servicedefs.LivepeerGatewayMetadataPublicHost]; ok {
		t.Fatalf("public_host must be synthesized by DiscoverServices, got static metadata %v", metadata)
	}
	if metadata[servicedefs.LivepeerGatewayMetadataPublicPort] != "443" {
		t.Fatalf("expected public port 443, got %q", metadata[servicedefs.LivepeerGatewayMetadataPublicPort])
	}
	if metadata[servicedefs.LivepeerGatewayMetadataPublicScheme] != "https" {
		t.Fatalf("expected public scheme https, got %q", metadata[servicedefs.LivepeerGatewayMetadataPublicScheme])
	}
	if _, ok := metadata["admin_host"]; ok {
		t.Fatalf("admin_host must not be published for the loopback-only CLI, got %v", metadata)
	}
	if _, ok := metadata["admin_port"]; ok {
		t.Fatalf("admin_port must not be published for the loopback-only CLI, got %v", metadata)
	}
}

func TestExtractInfraCredentialsFromSplitManifestEnvFiles(t *testing.T) {
	baseEnv := writeTestEnvFile(t, "DATABASE_PASSWORD=test-db-pass\n")
	secretsEnv := writeTestEnvFile(t, strings.Join([]string{
		"CLICKHOUSE_PASSWORD=test-ch-pass",
		"CLICKHOUSE_READONLY_PASSWORD=test-ch-ro-pass",
	}, "\n")+"\n")

	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{baseEnv, secretsEnv},
	}

	sharedEnv, err := inventory.LoadSharedEnv(manifest, "", "")
	if err != nil {
		t.Fatalf("LoadSharedEnv: %v", err)
	}
	creds := extractInfraCredentials(sharedEnv)
	if got := creds["postgres_password"]; got != "test-db-pass" {
		t.Fatalf("expected postgres_password from first env file, got %v", got)
	}
	if got := creds["clickhouse_password"]; got != "test-ch-pass" {
		t.Fatalf("expected clickhouse_password from second env file, got %v", got)
	}
	if got := creds["clickhouse_readonly_password"]; got != "test-ch-ro-pass" {
		t.Fatalf("expected clickhouse_readonly_password from second env file, got %v", got)
	}
	if _, ok := creds["postgres_user"]; ok {
		t.Fatalf("postgres_user should not be populated from env")
	}
}

func TestBuildServiceEnvVarsClusterEnvOverridesSharedAndIsOverriddenByInline(t *testing.T) {
	// Shared env declares a platform-wide S3 default. Cluster env (US cell)
	// overrides those secrets with the region-specific values. Per-service
	// inline Config still wins over both — this proves the four-step merge
	// order: shared → cluster → per-service env_file → inline config.
	sharedFile := writeTestEnvFile(t, "STORAGE_S3_ACCESS_KEY=platform-default\nSTORAGE_S3_BUCKET=platform-bucket\nSTORAGE_S3_ENDPOINT=https://platform.example\n")
	usEnv := writeTestEnvFile(t, "STORAGE_S3_ACCESS_KEY=r2-us-key\nSTORAGE_S3_BUCKET=frameworks-us-east\nSTORAGE_S3_ENDPOINT=https://r2.example\n")

	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{sharedFile},
		Clusters: map[string]inventory.ClusterConfig{
			"media-us-1": {
				Name:     "Media US East 1",
				EnvFiles: []string{usEnv},
				// Cluster S3 descriptor must agree with the Foghorn's EFFECTIVE env (inline bucket wins; endpoint from
				// this cluster's env file). Region unset → us-east-1 on both sides.
				S3Bucket:   "inline-override",
				S3Endpoint: "https://r2.example",
			},
			"media-eu-1": {
				Name: "Media EU 1",
				// EU has no cluster env_file, so it inherits the shared endpoint; the inline bucket still wins.
				S3Bucket:   "inline-override",
				S3Endpoint: "https://platform.example",
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {
				Enabled: true,
				Config: map[string]string{
					// Inline config wins over both shared and cluster.
					"STORAGE_S3_BUCKET": "inline-override",
				},
			},
		},
	}

	sharedEnv := testLoadSharedEnv(t, manifest)
	clusterEnvs, err := inventory.LoadClusterEnvs(manifest, "", "")
	if err != nil {
		t.Fatalf("LoadClusterEnvs: %v", err)
	}

	usEnvVars, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		ClusterID: "media-us-1",
	}, manifest, map[string]any{}, "", "", sharedEnv, clusterEnvs, "native")
	if err != nil {
		t.Fatalf("US buildServiceEnvVars: %v", err)
	}

	if got := usEnvVars["STORAGE_S3_ACCESS_KEY"]; got != "r2-us-key" {
		t.Errorf("cluster env did not override shared: STORAGE_S3_ACCESS_KEY = %q, want r2-us-key", got)
	}
	if got := usEnvVars["STORAGE_S3_ENDPOINT"]; got != "https://r2.example" {
		t.Errorf("cluster endpoint = %q, want https://r2.example", got)
	}
	if got := usEnvVars["STORAGE_S3_BUCKET"]; got != "inline-override" {
		t.Errorf("inline service config did not override cluster env: STORAGE_S3_BUCKET = %q, want inline-override", got)
	}

	euEnvVars, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		ClusterID: "media-eu-1",
	}, manifest, map[string]any{}, "", "", sharedEnv, clusterEnvs, "native")
	if err != nil {
		t.Fatalf("EU buildServiceEnvVars: %v", err)
	}

	// EU cluster has no env_files entry so it sees the platform default.
	if got := euEnvVars["STORAGE_S3_ACCESS_KEY"]; got != "platform-default" {
		t.Errorf("EU cluster without env_files leaked US value or lost shared: STORAGE_S3_ACCESS_KEY = %q, want platform-default", got)
	}
	if got := euEnvVars["STORAGE_S3_ENDPOINT"]; got != "https://platform.example" {
		t.Errorf("EU endpoint = %q, want https://platform.example", got)
	}
}

func TestBuildServiceEnvVarsKeepsInternalLeafForFoghornControl(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Clusters: map[string]inventory.ClusterConfig{
			"media-us-1": {Name: "Media US"},
		},
		Services: map[string]inventory.ServiceConfig{
			"navigator":  {Enabled: true, Host: "central-eu-1"},
			"foghorn-us": {Enabled: true, Deploy: "foghorn", Host: "regional-us-1", Cluster: "media-us-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn-us@regional-us-1",
		Type:      "foghorn",
		ServiceID: "foghorn-us",
		Host:      "regional-us-1",
		ClusterID: "media-us-1",
		Phase:     orchestrator.PhaseApplications,
	}, manifest, map[string]any{"service_token": "runtime-service-token"}, "", "", map[string]string{
		"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": strings.Repeat("ab", 32),
		"MEDIA_AUTHORITY_TRUST_SET":        `{"test":"public"}`,
		"FOGHORN_STATE_ENCRYPTION_KEY":     strings.Repeat("cd", 32),
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["GRPC_TLS_CERT_PATH"]; got != "/etc/frameworks/pki/services/foghorn/tls.crt" {
		t.Fatalf("GRPC_TLS_CERT_PATH = %q, want foghorn internal cert path", got)
	}
	if got := env["GRPC_TLS_KEY_PATH"]; got != "/etc/frameworks/pki/services/foghorn/tls.key" {
		t.Fatalf("GRPC_TLS_KEY_PATH = %q, want foghorn internal key path", got)
	}
	if got := env["CLUSTER_ID"]; got != "media-us-1" {
		t.Fatalf("CLUSTER_ID = %q, want media-us-1", got)
	}
}

// The reverse proxy is always co-located with the service it fronts, so the
// peer whose X-Forwarded-For may be believed follows from the deploy mode.
// Without this, a proxied service attributes every caller to the proxy: one
// shared rate-limit bucket and proxy-located geo scoring.
func TestBuildServiceEnvVarsDerivesProxyTrustFromDeployMode(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Clusters:   map[string]inventory.ClusterConfig{"media-eu-1": {Name: "Media EU"}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "regional-eu-1", Cluster: "media-eu-1"},
		},
	}
	newTask := func() *orchestrator.Task {
		return &orchestrator.Task{
			Name: "foghorn@regional-eu-1", Type: "foghorn", ServiceID: "foghorn",
			Host: "regional-eu-1", ClusterID: "media-eu-1", Phase: orchestrator.PhaseApplications,
		}
	}

	authorityEnv := map[string]string{
		"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": strings.Repeat("ab", 32),
		"MEDIA_AUTHORITY_TRUST_SET":        `{"test":"public"}`,
		"FOGHORN_STATE_ENCRYPTION_KEY":     strings.Repeat("cd", 32),
	}
	native, err := buildServiceEnvVars(newTask(), manifest, map[string]any{}, "", "", authorityEnv, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars(native): %v", err)
	}
	if got := native["TRUSTED_PROXY_CIDRS"]; got != "127.0.0.1/32,::1/128" {
		t.Errorf("native TRUSTED_PROXY_CIDRS = %q, want loopback only", got)
	}

	docker, err := buildServiceEnvVars(newTask(), manifest, map[string]any{}, "", "", authorityEnv, nil, "docker")
	if err != nil {
		t.Fatalf("buildServiceEnvVars(docker): %v", err)
	}
	if !strings.Contains(docker["TRUSTED_PROXY_CIDRS"], "172.16.0.0/12") {
		t.Errorf("docker TRUSTED_PROXY_CIDRS = %q, want the compose bridge range", docker["TRUSTED_PROXY_CIDRS"])
	}

	// Mesh peers are other machines, not a co-located proxy. Trusting them
	// would let any node in the cluster forge a caller's address.
	for mode, env := range map[string]map[string]string{"native": native, "docker": docker} {
		if strings.Contains(env["TRUSTED_PROXY_CIDRS"], "10.") {
			t.Errorf("%s TRUSTED_PROXY_CIDRS = %q, must not include the WireGuard mesh range", mode, env["TRUSTED_PROXY_CIDRS"])
		}
	}
}

// Operators must be able to override the derived value for a topology we did
// not anticipate, so it has to sit at the lowest precedence.
func TestBuildServiceEnvVarsProxyTrustIsOverridable(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Clusters:   map[string]inventory.ClusterConfig{"media-eu-1": {Name: "Media EU"}},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "regional-eu-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "foghorn@regional-eu-1", Type: "foghorn", ServiceID: "foghorn",
		Host: "regional-eu-1", ClusterID: "media-eu-1", Phase: orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "",
		map[string]string{
			"TRUSTED_PROXY_CIDRS":              "203.0.113.7/32",
			"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": strings.Repeat("ab", 32),
			"MEDIA_AUTHORITY_TRUST_SET":        `{"test":"public"}`,
			"FOGHORN_STATE_ENCRYPTION_KEY":     strings.Repeat("cd", 32),
		}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars: %v", err)
	}
	if got := env["TRUSTED_PROXY_CIDRS"]; got != "203.0.113.7/32" {
		t.Fatalf("TRUSTED_PROXY_CIDRS = %q, want the operator's value", got)
	}
}

func TestBuildServiceEnvVarsLoadsSplitManifestEnvFiles(t *testing.T) {
	baseEnv := writeTestEnvFile(t, strings.Join([]string{
		"ARBITRUM_RPC_ENDPOINT=https://arb.example",
	}, "\n")+"\n")
	secretsEnv := writeTestEnvFile(t, "LIVEPEER_ETH_ACCT_ADDR=0xabc123\n")

	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{baseEnv, secretsEnv},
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

	if got := env["eth_url"]; got != "https://arb.example" {
		t.Fatalf("expected eth_url from first env file, got %q", got)
	}
	if got := env["eth_acct_addr"]; got != "0xabc123" {
		t.Fatalf("expected eth_acct_addr from second env file, got %q", got)
	}
	if got := env["gateway_host"]; got != "" {
		t.Fatalf("gateway_host must not be auto-derived for an M:N gateway pool, got %q", got)
	}
}

func TestBuildServiceEnvVarsDerivesSharedRuntimeValues(t *testing.T) {
	baseEnv := writeTestEnvFile(t, strings.Join([]string{
		"FROM_EMAIL=info@frameworks.network",
		"X402_GAS_WALLET_ADDRESS=0xabc123",
	}, "\n")+"\n")

	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{baseEnv},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
	}, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["BRAND_DOMAIN"]; got != "frameworks.network" {
		t.Fatalf("expected BRAND_DOMAIN from manifest root_domain, got %q", got)
	}
	if got := env["FROM_EMAIL"]; got != "info@frameworks.network" {
		t.Fatalf("expected FROM_EMAIL from env files, got %q", got)
	}
	if got := env["X402_GAS_WALLET_ADDRESS"]; got != "0xabc123" {
		t.Fatalf("expected X402_GAS_WALLET_ADDRESS from env files, got %q", got)
	}
	if got := env["DATABASE_USER"]; got != "foghorn" {
		t.Fatalf("expected DATABASE_USER to default to service name, got %q", got)
	}
}

func TestBuildServiceEnvVarsDerivesRegionFromHostLabels(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"regional-us-1": {
				Labels: map[string]string{
					"region": "us-east",
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "regional-us-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "regional-us-1",
	}, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["REGION"]; got != "us-east" {
		t.Fatalf("expected REGION from host labels, got %q", got)
	}
}

func TestValidateInternalGRPCTLSCoverageRejectsHostWithoutPrivateer(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.1", Roles: []string{"control"}},
			"core-2": {ExternalIP: "10.0.0.2", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"navigator":     {Enabled: true, Host: "core-1"},
			"quartermaster": {Enabled: true, Host: "core-2"},
			"privateer":     {Enabled: true, Host: "core-1"},
		},
	}

	err := validateInternalGRPCTLSCoverage(manifest)
	if err == nil {
		t.Fatal("expected internal gRPC TLS coverage validation to fail")
	}
	if !strings.Contains(err.Error(), "core-2") {
		t.Fatalf("expected uncovered host in error, got %v", err)
	}
}

func TestBuildServiceEnvVarsProductionForcesSecureDefaults(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+strings.Join([]string{
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_FILE=/etc/frameworks/ca/root.crt",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_FILE=/etc/frameworks/ca/intermediate.crt",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_FILE=/etc/frameworks/ca/intermediate.key",
		"PLATFORM_ADMIN_PASSWORD=bootstrap-only",
	}, "\n")+"\n")

	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Clusters: map[string]inventory.ClusterConfig{
			"cluster-a": {Name: "Cluster A"},
		},
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.1", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"navigator": {Enabled: true, Host: "core-1"},
			"foghorn":   {Enabled: true, Host: "core-1"},
		},
	}
	task := &orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "core-1",
		ClusterID: "cluster-a",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}
	if env["BUILD_ENV"] != "production" {
		t.Fatalf("expected BUILD_ENV=production, got %q", env["BUILD_ENV"])
	}
	if env["GRPC_ALLOW_INSECURE"] != "false" {
		t.Fatalf("expected GRPC_ALLOW_INSECURE=false, got %q", env["GRPC_ALLOW_INSECURE"])
	}
	if _, ok := env["NODE_ENV"]; ok {
		t.Fatalf("expected NODE_ENV to be absent from service env, got %q", env["NODE_ENV"])
	}
	if _, ok := env["DECKLOG_USE_TLS"]; ok {
		t.Fatalf("expected DECKLOG_USE_TLS to be absent from service env, got %q", env["DECKLOG_USE_TLS"])
	}
	if _, ok := env["PLATFORM_ADMIN_PASSWORD"]; ok {
		t.Fatal("expected bootstrap-only password to be absent from service env")
	}
}

func TestServiceEnvContractProductionRequiresNavigatorManagedCA(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets)
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.1", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"navigator": {Enabled: true, Host: "core-1", Config: map[string]string{
				"DATABASE_URL":          "postgres://navigator:pw@db.internal:5432/navigator",
				"ACME_EMAIL":            "ops@frameworks.network",
				"CLOUDFLARE_API_TOKEN":  "cf-token",
				"CLOUDFLARE_ZONE_ID":    "cf-zone",
				"CLOUDFLARE_ACCOUNT_ID": "cf-account",
			}},
		},
	}
	task := &orchestrator.Task{
		Name:      "navigator",
		Type:      "navigator",
		ServiceID: "navigator",
		Host:      "core-1",
		ClusterID: "cluster-a",
		Phase:     orchestrator.PhaseApplications,
	}

	config, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", testLoadSharedEnv(t, manifest), nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	err = validateTaskServiceEnvContract(manifest, task, config)
	if err == nil {
		t.Fatal("expected managed CA env validation to fail")
	}
	if !strings.Contains(err.Error(), "NAVIGATOR_INTERNAL_CA_ROOT_CERT_FILE") {
		t.Fatalf("expected missing CA env vars in error, got %v", err)
	}
}

func TestBuildServiceEnvVarsProductionAcceptsNavigatorManagedCABase64Env(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+strings.Join([]string{
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64=cm9vdA==",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64=aW50ZXJtZWRpYXRl",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64=a2V5",
	}, "\n")+"\n")

	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.1", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"navigator": {Enabled: true, Host: "core-1"},
		},
	}
	task := &orchestrator.Task{
		Name:      "navigator",
		Type:      "navigator",
		ServiceID: "navigator",
		Host:      "core-1",
		ClusterID: "cluster-a",
		Phase:     orchestrator.PhaseApplications,
	}

	if _, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native"); err != nil {
		t.Fatalf("expected base64 CA envs to satisfy prod validation, got %v", err)
	}
}

func TestBuildServiceEnvVarsUsesMeshHostsForBackendDependencies(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"central-eu-1":  {ExternalIP: "10.0.0.10", WireguardIP: "10.88.0.10", Roles: []string{"control"}},
			"regional-eu-1": {ExternalIP: "10.0.0.11", Roles: []string{"services"}},
			"yuga-eu-1":     {ExternalIP: "10.0.0.12", Roles: []string{"infrastructure"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Port:    5433,
				Nodes: []inventory.PostgresNode{
					{Host: "yuga-eu-1", ID: 1},
				},
				Instances: []inventory.PostgresInstance{
					{
						Name: "chatwoot",
						Host: "central-eu-1",
						Port: 5432,
					},
				},
			},
			ClickHouse: &inventory.ClickHouseConfig{
				Enabled: true,
				Nodes:   []inventory.ClickHouseNode{{Host: "yuga-eu-1", ID: 1}},
				Port:    9000,
			},
			Kafka: &inventory.KafkaConfig{
				Enabled: true,
				Brokers: []inventory.KafkaBroker{
					{Host: "central-eu-1", ID: 1, Port: 9092},
					{Host: "regional-eu-1", ID: 2, Port: 9093},
				},
			},
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{
					{Name: "foghorn", Host: "central-eu-1", Port: 6379},
					{Name: "chatwoot", Host: "central-eu-1", Port: 6380},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn":  {Enabled: true, Host: "central-eu-1"},
			"chandler": {Enabled: true, Host: "central-eu-1", Port: 18020},
			"listmonk": {Enabled: true, Host: "central-eu-1", Port: 9001},
			"chatwoot": {Enabled: true, Host: "central-eu-1", Port: 18092},
		},
	}
	task := &orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "central-eu-1",
		ClusterID: "cluster-a",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if env["DATABASE_HOST"] != "yuga-eu-1.internal" {
		t.Fatalf("expected DATABASE_HOST to use mesh host, got %q", env["DATABASE_HOST"])
	}
	if env["DATABASE_URL"] != "postgres://foghorn@yuga-eu-1.internal:5433/foghorn?sslmode=disable" {
		t.Fatalf("expected DATABASE_URL to use mesh host with service-level user and database, got %q", env["DATABASE_URL"])
	}
	if env["POSTGRES_CHATWOOT_HOST"] != "127.0.0.1" {
		t.Fatalf("expected POSTGRES_CHATWOOT_HOST to use loopback for colocated Postgres, got %q", env["POSTGRES_CHATWOOT_HOST"])
	}
	if env["POSTGRES_CHATWOOT_PORT"] != "5432" {
		t.Fatalf("expected POSTGRES_CHATWOOT_PORT to use named instance port, got %q", env["POSTGRES_CHATWOOT_PORT"])
	}
	if env["POSTGRES_CHATWOOT_ADDR"] != "127.0.0.1:5432" {
		t.Fatalf("expected POSTGRES_CHATWOOT_ADDR to use loopback endpoint, got %q", env["POSTGRES_CHATWOOT_ADDR"])
	}
	if env["KAFKA_BROKERS"] != "central-eu-1.internal:9092,regional-eu-1.internal:9093" {
		t.Fatalf("expected KAFKA_BROKERS to use mesh hosts, got %q", env["KAFKA_BROKERS"])
	}
	if env["CLICKHOUSE_ADDR"] != "yuga-eu-1.internal:9000" {
		t.Fatalf("expected CLICKHOUSE_ADDR to use mesh host, got %q", env["CLICKHOUSE_ADDR"])
	}
	if env["REDIS_FOGHORN_ADDR"] != "127.0.0.1:6379" {
		t.Fatalf("expected REDIS_FOGHORN_ADDR to use loopback for colocated Redis, got %q", env["REDIS_FOGHORN_ADDR"])
	}
	if env["REDIS_CHATWOOT_ADDR"] != "127.0.0.1:6380" {
		t.Fatalf("expected REDIS_CHATWOOT_ADDR to use loopback for colocated Redis, got %q", env["REDIS_CHATWOOT_ADDR"])
	}
	if _, ok := env["CHANDLER_HOST"]; ok {
		t.Fatalf("expected CHANDLER_HOST not to be auto-generated as an internal dependency, got %q", env["CHANDLER_HOST"])
	}
	if env["CHANDLER_INTERNAL_URL"] != "http://central-eu-1.internal:18020" {
		t.Fatalf("expected CHANDLER_INTERNAL_URL to use Chandler host mesh URL, got %q", env["CHANDLER_INTERNAL_URL"])
	}
	if env["LISTMONK_URL"] != "http://central-eu-1.internal:9001" {
		t.Fatalf("expected LISTMONK_URL to use mesh host, got %q", env["LISTMONK_URL"])
	}
	if env["CHATWOOT_HOST"] != "central-eu-1.internal" {
		t.Fatalf("expected CHATWOOT_HOST to use mesh host, got %q", env["CHATWOOT_HOST"])
	}
}

func TestBuildServiceEnvVarsUsesMeshIPForColocatedChatwootRedis(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"central-eu-1": {ExternalIP: "10.0.0.10", WireguardIP: "10.88.0.10", Roles: []string{"control"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{
					{Name: "chatwoot", Host: "central-eu-1", Port: 6380, Password: "${REDIS_CHATWOOT_PASSWORD}"},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"chatwoot": {Enabled: true, Host: "central-eu-1", Port: 18092},
		},
	}
	task := &orchestrator.Task{
		Name:      "chatwoot",
		Type:      "chatwoot",
		ServiceID: "chatwoot",
		Host:      "central-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", map[string]string{
		"REDIS_CHATWOOT_PASSWORD": "redis-secret",
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}
	if env["REDIS_CHATWOOT_ADDR"] != "10.88.0.10:6380" {
		t.Fatalf("expected REDIS_CHATWOOT_ADDR to use mesh IP for colocated Chatwoot Redis, got %q", env["REDIS_CHATWOOT_ADDR"])
	}
	if env["REDIS_CHATWOOT_PASSWORD"] != "redis-secret" {
		t.Fatalf("expected REDIS_CHATWOOT_PASSWORD to come from Redis instance config, got %q", env["REDIS_CHATWOOT_PASSWORD"])
	}
}

func TestBuildServiceEnvVarsIncludesFoghornRedisPasswordInURL(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"media-eu-1": {ExternalIP: "10.0.0.20", WireguardIP: "10.88.0.20", Roles: []string{"media"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{
					{Name: "foghorn", Host: "media-eu-1", Port: 6380, Password: "${REDIS_FOGHORN_PASSWORD}"},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "media-eu-1"},
		},
	}
	task := &orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "media-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", map[string]string{
		"REDIS_FOGHORN_PASSWORD": "redis secret",
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}
	if env["REDIS_URL"] != "redis://:redis+secret@127.0.0.1:6380" {
		t.Fatalf("expected Foghorn REDIS_URL to include password, got %q", env["REDIS_URL"])
	}
}

func TestBuildServiceEnvVarsIncludesFoghornSentinelPassword(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.11", WireguardIP: "10.88.0.11"},
			"regional-eu-2": {ExternalIP: "10.0.0.12", WireguardIP: "10.88.0.12"},
			"regional-eu-3": {ExternalIP: "10.0.0.13", WireguardIP: "10.88.0.13"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Instances: []inventory.RedisInstance{{
					Name:       "foghorn",
					Mode:       "sentinel",
					Host:       "regional-eu-1",
					Port:       6379,
					Password:   "${REDIS_FOGHORN_PASSWORD}",
					MasterName: "foghorn",
					Sentinels: []inventory.RedisSentinelNode{
						{Host: "regional-eu-1"},
						{Host: "regional-eu-2"},
						{Host: "regional-eu-3"},
					},
				}},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "regional-eu-2"},
		},
	}
	task := &orchestrator.Task{
		Name:      "foghorn-eu",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "regional-eu-2",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", map[string]string{
		"REDIS_FOGHORN_PASSWORD": "redis secret",
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}
	if env["REDIS_MODE"] != "sentinel" {
		t.Fatalf("REDIS_MODE = %q, want sentinel", env["REDIS_MODE"])
	}
	if env["REDIS_ADDRS"] != "regional-eu-1.internal:26379,regional-eu-2.internal:26379,regional-eu-3.internal:26379" {
		t.Fatalf("REDIS_ADDRS = %q, want the manifest Sentinel quorum", env["REDIS_ADDRS"])
	}
	if env["REDIS_MASTER_NAME"] != "foghorn" {
		t.Fatalf("REDIS_MASTER_NAME = %q, want foghorn", env["REDIS_MASTER_NAME"])
	}
	if _, ok := env["REDIS_URL"]; ok {
		t.Fatalf("REDIS_URL must not be emitted for Sentinel topology, got %q", env["REDIS_URL"])
	}
	if env["REDIS_PASSWORD"] != "redis secret" {
		t.Fatalf("REDIS_PASSWORD = %q, want redis secret", env["REDIS_PASSWORD"])
	}
	if env["REDIS_SENTINEL_PASSWORD"] != "redis secret" {
		t.Fatalf("REDIS_SENTINEL_PASSWORD = %q, want redis secret", env["REDIS_SENTINEL_PASSWORD"])
	}
}

func TestBuildServiceEnvVarsBindsDeclaredPostgresInstanceDatabase(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.11"},
			"regional-eu-2": {ExternalIP: "10.0.0.12"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-eu-1": {Name: "Media EU"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Instances: []inventory.PostgresInstance{
					{
						Name:     "regional-db",
						Host:     "regional-eu-1",
						Port:     5432,
						Password: "instance-secret",
						Databases: []inventory.DatabaseConfig{
							{Name: "foghorn_eu", Owner: "foghorn_eu"},
						},
					},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {
				Enabled: true,
				Deploy:  "foghorn",
				Host:    "regional-eu-2",
				Cluster: "media-eu-1",
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn-eu@regional-eu-2",
		Type:      "foghorn",
		ServiceID: "foghorn-eu",
		Host:      "regional-eu-2",
		ClusterID: "media-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "", map[string]string{
		"DATABASE_RUNTIME_PASSWORD":             "runtime-secret",
		"POSTGRES_REGIONAL_DB_RUNTIME_PASSWORD": "instance-runtime-secret",
	}, map[string]map[string]string{
		"media-eu-1": {"DATABASE_PASSWORD": "wrong-cluster-default", "DATABASE_RUNTIME_PASSWORD": "runtime-secret"},
	}, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["DATABASE_HOST"]; got != "regional-eu-1.internal" {
		t.Fatalf("DATABASE_HOST = %q, want regional-eu-1.internal", got)
	}
	if got := env["DATABASE_USER"]; got != "foghorn_eu" {
		t.Fatalf("DATABASE_USER = %q, want foghorn_eu", got)
	}
	if got := env["DATABASE_NAME"]; got != "foghorn_eu" {
		t.Fatalf("DATABASE_NAME = %q, want foghorn_eu", got)
	}
	if got := env["DATABASE_PASSWORD"]; got != "instance-secret" {
		t.Fatalf("DATABASE_PASSWORD = %q, want instance-secret", got)
	}
	if !strings.Contains(env["DATABASE_URL"], "foghorn_eu:instance-secret@regional-eu-1.internal:5432/foghorn_eu") {
		t.Fatalf("DATABASE_URL did not use declared instance credentials: %q", env["DATABASE_URL"])
	}

	manifest.Infrastructure.Postgres.Instances[0].Databases[0].RuntimeRole = "foghorn_eu_runtime"
	env, err = buildServiceEnvVars(&orchestrator.Task{
		Name:      "foghorn-eu@regional-eu-2",
		Type:      "foghorn",
		ServiceID: "foghorn-eu",
		Host:      "regional-eu-2",
		ClusterID: "media-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "", map[string]string{
		"DATABASE_RUNTIME_PASSWORD":             "runtime-secret",
		"POSTGRES_REGIONAL_DB_RUNTIME_PASSWORD": "instance-runtime-secret",
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars with runtime role returned error: %v", err)
	}
	if got := env["DATABASE_USER"]; got != "foghorn_eu_runtime" {
		t.Fatalf("DATABASE_USER with explicit runtime role = %q, want foghorn_eu_runtime", got)
	}
	if !strings.Contains(env["DATABASE_URL"], "foghorn_eu_runtime:instance-runtime-secret@regional-eu-1.internal:5432/foghorn_eu") {
		t.Fatal("DATABASE_URL did not opt into the declared runtime role and instance-scoped password")
	}

	config, err := buildTaskConfig(&orchestrator.Task{
		Name:       "postgres@regional-db",
		Type:       "postgres",
		ServiceID:  "postgres",
		InstanceID: "regional-db",
		Host:       "regional-eu-1",
		Phase:      orchestrator.PhaseInfrastructure,
	}, manifest, map[string]any{}, false, "", map[string]string{
		"DATABASE_RUNTIME_PASSWORD":             "runtime-secret",
		"POSTGRES_REGIONAL_DB_RUNTIME_PASSWORD": "instance-runtime-secret",
	}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig for named postgres: %v", err)
	}
	databases := config.Metadata["databases"].([]map[string]string)
	if got := databases[0]["runtime_password"]; got != env["DATABASE_PASSWORD"] {
		t.Fatal("provisioned runtime password differs from service password")
	}
}

func TestBuildServiceEnvVarsPrefersDeclaredDatabasePassword(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"central-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Instances: []inventory.PostgresInstance{
					{
						Name: "support",
						Host: "central-eu-1",
						Port: 5432,
						Databases: []inventory.DatabaseConfig{
							{Name: "metabase", Owner: "metabase"},
						},
					},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"metabase": {
				Enabled: true,
				Mode:    "docker",
				Host:    "central-eu-1",
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "metabase@central-eu-1",
		Type:      "metabase",
		ServiceID: "metabase",
		Host:      "central-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "", map[string]string{
		"POSTGRES_SUPPORT_PASSWORD":  "support-secret",
		"POSTGRES_METABASE_PASSWORD": "metabase-secret",
	}, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	if got := env["DATABASE_HOST"]; got != "127.0.0.1" {
		t.Fatalf("DATABASE_HOST = %q, want 127.0.0.1", got)
	}
	if got := env["DATABASE_PASSWORD"]; got != "metabase-secret" {
		t.Fatalf("DATABASE_PASSWORD = %q, want metabase-secret", got)
	}
	if !strings.Contains(env["DATABASE_URL"], "metabase:metabase-secret@127.0.0.1:5432/metabase") {
		t.Fatalf("DATABASE_URL did not use declared database credentials: %q", env["DATABASE_URL"])
	}
}

func TestDatabaseConfigsToMetadataUsesPerDatabasePassword(t *testing.T) {
	items := databaseConfigsToMetadata([]inventory.DatabaseConfig{
		{Name: "chatwoot", Owner: "chatwoot"},
		{Name: "metabase", Owner: "metabase"},
	}, "support-secret", map[string]string{
		"POSTGRES_METABASE_PASSWORD":         "metabase-secret",
		"POSTGRES_METABASE_RUNTIME_PASSWORD": "metabase-runtime-secret",
		"DATABASE_RUNTIME_PASSWORD":          "support-runtime-secret",
	})

	got := map[string]string{}
	for _, item := range items {
		got[item["name"]] = item["password"]
	}
	if got["chatwoot"] != "support-secret" {
		t.Fatalf("chatwoot password = %q, want support-secret", got["chatwoot"])
	}
	if got["metabase"] != "metabase-secret" {
		t.Fatalf("metabase password = %q, want metabase-secret", got["metabase"])
	}
	if items[0]["runtime_password"] != "support-runtime-secret" || items[1]["runtime_password"] != "metabase-runtime-secret" {
		t.Fatal("runtime passwords do not follow independent database overrides")
	}
}

func TestDatabaseConfigsToMetadataUsesNamedInstanceRuntimePassword(t *testing.T) {
	items := databaseConfigsToMetadataWithRuntimePrefix([]inventory.DatabaseConfig{
		{Name: "foghorn_eu", Owner: "foghorn_eu", RuntimeRole: "foghorn_eu_runtime"},
	}, "owner-secret", "POSTGRES_FOGHORN_EU_INSTANCE", map[string]string{
		"DATABASE_RUNTIME_PASSWORD":                     "shared-runtime-secret",
		"POSTGRES_FOGHORN_EU_INSTANCE_RUNTIME_PASSWORD": "instance-runtime-secret",
	})
	if got := items[0]["runtime_password"]; got != "instance-runtime-secret" {
		t.Fatal("runtime password did not use the named-instance override")
	}
}

func TestInfrastructureRuntimeRolePreflightRunsBeforeRemoteProvisioning(t *testing.T) {
	config := provisioner.ServiceConfig{Metadata: map[string]any{
		"postgres_password": "owner-secret",
		"databases": []map[string]string{{
			"name": "quartermaster", "owner": "quartermaster", "runtime_role": "quartermaster_runtime",
		}},
	}}
	err := validateInfrastructureRuntimeRoleConfig("postgres", config)
	if err == nil || !strings.Contains(err.Error(), "has no runtime password") {
		t.Fatalf("runtime-role preflight error = %v, want missing-password rejection", err)
	}
	if strings.Contains(err.Error(), "owner-secret") {
		t.Fatalf("runtime-role preflight leaked a credential: %v", err)
	}
}

// TestDeclaredPostgresDatabase_AliasedFoghornRequiresPerCellDB asserts an ALIASED Foghorn (foghorn-eu deploying
// as foghorn) must NEVER fall back to the shared deploy database `foghorn`. Each cell needs its own physical database
// (cell_storage_identity is singleton), so with no per-cell database declared the resolver reports "not found" rather
// than silently binding the shared one. A non-aliased Foghorn still binds its deploy database directly.
func TestDeclaredPostgresDatabase_AliasedFoghornRequiresPerCellDB(t *testing.T) {
	manifest := &inventory.Manifest{
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled:   true,
				Databases: []inventory.DatabaseConfig{{Name: "foghorn"}},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			// Aliased but NOT clustered, so `foghorn` stays un-expanded and only the shared DB exists.
			"foghorn-eu": {Enabled: true, Deploy: "foghorn"},
		},
	}
	aliased := &orchestrator.Task{ServiceID: "foghorn-eu", Type: "foghorn"}
	if _, _, ok := declaredPostgresDatabaseForService(aliased, manifest, map[string]string{}); ok {
		t.Fatal("aliased foghorn-eu must NOT fall back to the shared deploy database `foghorn`")
	}
	nonAliased := &orchestrator.Task{ServiceID: "foghorn", Type: "foghorn"}
	if _, db, ok := declaredPostgresDatabaseForService(nonAliased, manifest, map[string]string{}); !ok || db.Name != "foghorn" {
		t.Fatalf("non-aliased foghorn must bind the deploy database, got ok=%v db=%q", ok, db.Name)
	}
}

// TestValidateClusteredFoghornDatabases pins the planning-time refusal: a clustered, aliased Foghorn without a per-cell
// database is rejected up front, while the canonical per-cell expansion satisfies it.
func TestValidateClusteredFoghornDatabases(t *testing.T) {
	build := func(dbs []inventory.DatabaseConfig) *inventory.Manifest {
		return &inventory.Manifest{
			Infrastructure: inventory.InfrastructureConfig{
				Postgres: &inventory.PostgresConfig{Enabled: true, Databases: dbs},
			},
			Services: map[string]inventory.ServiceConfig{
				"foghorn-eu": {Enabled: true, Deploy: "foghorn", Cluster: "media-eu-1"},
				"foghorn-us": {Enabled: true, Deploy: "foghorn", Cluster: "media-us-1"},
			},
		}
	}
	// The logical `foghorn` expands to foghorn_eu/foghorn_us per cell → satisfied.
	if err := validateClusteredFoghornDatabases(build([]inventory.DatabaseConfig{{Name: "foghorn"}})); err != nil {
		t.Fatalf("per-cell expansion must satisfy the check: %v", err)
	}
	// No Foghorn database declared → the clustered aliases have no per-cell database → refuse.
	if err := validateClusteredFoghornDatabases(build(nil)); err == nil {
		t.Fatal("a clustered Foghorn with no per-cell database must be rejected during planning")
	}
}

func TestValidateRequiredServiceDependencies(t *testing.T) {
	build := func(profile string, withBosun bool) *inventory.Manifest {
		services := map[string]inventory.ServiceConfig{"bridge": {Enabled: true}}
		for _, svc := range []string{"commodore", "periscope-query", "purser", "quartermaster", "signalman", "decklog"} {
			services[svc] = inventory.ServiceConfig{Enabled: true}
		}
		if withBosun {
			services["bosun"] = inventory.ServiceConfig{Enabled: true}
		}
		return &inventory.Manifest{Profile: profile, Services: services}
	}
	if err := validateRequiredServiceDependencies(build("staging", true)); err != nil {
		t.Fatalf("a manifest enabling every required dependency must pass: %v", err)
	}
	err := validateRequiredServiceDependencies(build("staging", false))
	if err == nil || !strings.Contains(err.Error(), "bridge requires bosun (BOSUN_GRPC_ADDR") {
		t.Fatalf("bridge without bosun = %v, want a bridge requires bosun error", err)
	}
	if err := validateRequiredServiceDependencies(build("dev", false)); err != nil {
		t.Fatalf("dev profiles are exempt: %v", err)
	}
}

// TestValidateClusteredFoghornEffectiveDB asserts the FINAL rendered DSN/name for a clustered Foghorn must be
// its own per-cell database. An explicit DATABASE_NAME/DATABASE_URL — or a fallback to the shared deploy database —
// that points a cell elsewhere is refused, on every env-building path (provision, apply, diff, dry-run).
func TestValidateClusteredFoghornEffectiveDB(t *testing.T) {
	manifest := &inventory.Manifest{
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Enabled: true, Databases: []inventory.DatabaseConfig{{Name: "foghorn"}}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Cluster: "media-eu-1"},
		},
	}
	eu := &orchestrator.Task{Type: "foghorn", ServiceID: "foghorn-eu"}

	pass := []struct {
		name string
		env  map[string]string
	}{
		{"matching DATABASE_NAME", map[string]string{"DATABASE_NAME": "foghorn_eu"}},
		{"matching DATABASE_URL", map[string]string{"DATABASE_URL": "postgres://u:p@h:5432/foghorn_eu?load_balance=true"}},
	}
	for _, c := range pass {
		if err := validateClusteredFoghornEffectiveDB(eu, manifest, c.env); err != nil {
			t.Errorf("%s must pass: %v", c.name, err)
		}
	}

	refuse := []struct {
		name string
		env  map[string]string
	}{
		{"cross-cell via DATABASE_NAME", map[string]string{"DATABASE_NAME": "foghorn_us"}},
		{"cross-cell via DATABASE_URL", map[string]string{"DATABASE_URL": "postgres://h/foghorn_us"}},
		// pgx honors ?dbname= AFTER the path: path says foghorn_eu but the driver connects to foghorn_us. A path-only
		// reader would wrongly pass this; the runtime pgx parser catches it.
		{"cross-cell via dbname override", map[string]string{"DATABASE_URL": "postgres://h:5432/foghorn_eu?dbname=foghorn_us"}},
		{"shared deploy database", map[string]string{"DATABASE_NAME": "foghorn"}},
		{"no resolvable database", map[string]string{}},
	}
	for _, c := range refuse {
		if err := validateClusteredFoghornEffectiveDB(eu, manifest, c.env); err == nil {
			t.Errorf("%s must be refused", c.name)
		}
	}

	// A non-aliased single Foghorn is unaffected (binds its deploy database directly).
	solo := &orchestrator.Task{Type: "foghorn", ServiceID: "foghorn"}
	if err := validateClusteredFoghornEffectiveDB(solo, manifest, map[string]string{"DATABASE_NAME": "foghorn"}); err != nil {
		t.Errorf("non-aliased foghorn must be unaffected: %v", err)
	}

	// EXTERNAL database (managed Postgres disabled/omitted): the fence still applies to the rendered DSN. A clustered
	// cell given an explicit cross-cell/shared DATABASE_URL must be refused; with no DSN at all there is nothing to bind.
	external := &inventory.Manifest{
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Cluster: "media-eu-1"},
		},
	}
	if err := validateClusteredFoghornEffectiveDB(eu, external, map[string]string{"DATABASE_URL": "postgres://h/foghorn_us"}); err == nil {
		t.Error("external cross-cell DATABASE_URL must be refused even with managed Postgres disabled")
	}
	if err := validateClusteredFoghornEffectiveDB(eu, external, map[string]string{"DATABASE_URL": "postgres://h/foghorn_eu"}); err != nil {
		t.Errorf("external matching DATABASE_URL must pass: %v", err)
	}
	if err := validateClusteredFoghornEffectiveDB(eu, external, map[string]string{}); err != nil {
		t.Errorf("no DSN and no managed Postgres must be a no-op: %v", err)
	}
}

// TestValidateClusteredFoghornEffectiveDB_IgnoresAmbientPGEnv asserts the fence reflects ONLY the explicit rendered DSN,
// never the provisioning shell's ambient PG* environment (which pgx.ParseConfig would otherwise merge in but which the
// deployed Foghorn does not receive). A hostile PGDATABASE must neither rescue an incomplete DSN nor change a good one.
func TestValidateClusteredFoghornEffectiveDB_IgnoresAmbientPGEnv(t *testing.T) {
	// Hostile ambient environment for the whole test.
	t.Setenv("PGDATABASE", "foghorn_us")
	t.Setenv("PGSERVICE", "foghorn-us")

	manifest := &inventory.Manifest{
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Enabled: true, Databases: []inventory.DatabaseConfig{{Name: "foghorn"}}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Cluster: "media-eu-1"},
		},
	}
	eu := &orchestrator.Task{Type: "foghorn", ServiceID: "foghorn-eu"}

	// An explicit, correct per-cell DSN must pass even though PGDATABASE names a different cell.
	if err := validateClusteredFoghornEffectiveDB(eu, manifest, map[string]string{"DATABASE_URL": "postgres://h:5432/foghorn_eu"}); err != nil {
		t.Errorf("explicit foghorn_eu DSN must pass regardless of ambient PGDATABASE: %v", err)
	}
	// A DSN with NO explicit database must FAIL closed — the ambient PGDATABASE=foghorn_eu must NOT rescue it.
	if err := validateClusteredFoghornEffectiveDB(eu, manifest, map[string]string{"DATABASE_URL": "postgres://h:5432/"}); err == nil {
		t.Error("a DSN with no explicit database must fail closed, not inherit ambient PGDATABASE")
	}
	// Sanity: the extractor itself never reads ambient env.
	if db, ok := canonicalDatabaseFromURL("postgres://h:5432/"); ok {
		t.Errorf("canonicalDatabaseFromURL must reject a db-less DSN, got %q (ambient leak?)", db)
	}
}

// TestCanonicalDatabaseFromURL pins that the DSN fence accepts ONLY the strict canonical form and refuses every state
// the runtime pgx driver would read differently — so a partial-parser normalization can never let a cross-cell or
// db-less DSN pass the per-cell fence.
func TestCanonicalDatabaseFromURL(t *testing.T) {
	accept := map[string]string{
		"postgres://h:5432/foghorn_eu":                              "foghorn_eu",
		"postgresql://h/foghorn_eu":                                 "foghorn_eu",
		"postgres://u:p@h1,h2,h3/foghorn_eu?load_balance=true":      "foghorn_eu", // canonical multi-host form
		"postgres://h/foghorn_eu?sslmode=disable&connect_timeout=5": "foghorn_eu", // non-dbname query params are fine
	}
	for dsn, want := range accept {
		if db, ok := canonicalDatabaseFromURL(dsn); !ok || db != want {
			t.Errorf("canonicalDatabaseFromURL(%q) = (%q, %v), want (%q, true)", dsn, db, ok, want)
		}
	}
	// Every counterexample the driver reads differently than a partial parser would — all must be REFUSED (fail closed).
	refuse := []string{
		"postgres://h/foghorn_eu?dbname=",                 // pgx: empty database override; a path-fallback parser would pass foghorn_eu
		"postgres://h/foghorn_eu?dbname=foghorn_us",       // pgx: dbname overrides path (cross-cell)
		"postgres://h/foghorn_eu?dbname=%20foghorn_eu%20", // pgx preserves the spaces
		"postgres://h/foghorn_eu/",                        // pgx retains the trailing slash in the database name
		"postgres://h/%20foghorn_eu%20",                   // pgx preserves whitespace in the database name
		"host=h dbname=foghorn_eu",                        // keyword/value DSN: quoting/escaping a Fields split cannot model
		"postgres://h/",                                   // no database
		"postgres://h",                                    // no path
		"not a dsn",                                       // not a URL
		" postgres://h/foghorn_eu",                        // leading whitespace the runtime parses verbatim
		"postgres://h/foghorn_eu ",                        // trailing whitespace
		" postgres://h/foghorn_eu ",                       // both
	}
	for _, dsn := range refuse {
		if db, ok := canonicalDatabaseFromURL(dsn); ok {
			t.Errorf("canonicalDatabaseFromURL(%q) must be refused, got (%q, true)", dsn, db)
		}
	}
}

func TestYugabyteDatabaseMetadataUsesClusterPasswordForServiceDatabase(t *testing.T) {
	manifest := &inventory.Manifest{
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {
				Enabled: true,
				Deploy:  "foghorn",
				Cluster: "media-eu-1",
			},
			"foghorn-us": {
				Enabled: true,
				Deploy:  "foghorn",
				Cluster: "media-us-1",
			},
		},
	}
	databases := []inventory.DatabaseConfig{
		{Name: "foghorn_eu", Owner: "foghorn_eu"},
		{Name: "foghorn_us", Owner: "foghorn_us"},
		{Name: "quartermaster", Owner: "quartermaster"},
	}
	items := yugabyteDatabaseConfigsToMetadata(databases, manifest, map[string]string{
		"DATABASE_PASSWORD":         "shared-secret",
		"DATABASE_RUNTIME_PASSWORD": "shared-runtime-secret",
	}, map[string]map[string]string{
		"media-eu-1": {
			"DATABASE_PASSWORD":                    "eu-secret",
			"DATABASE_RUNTIME_PASSWORD":            "eu-runtime-secret",
			"POSTGRES_FOGHORN_EU_RUNTIME_PASSWORD": "eu-database-runtime-secret",
		},
		"media-us-1": {"DATABASE_PASSWORD": "us-secret", "DATABASE_RUNTIME_PASSWORD": "us-runtime-secret"},
	}, "shared-secret")

	got := map[string]string{}
	runtimeGot := map[string]string{}
	for _, item := range items {
		got[item["name"]] = item["password"]
		runtimeGot[item["name"]] = item["runtime_password"]
	}
	if got["foghorn_eu"] != "eu-secret" {
		t.Fatalf("foghorn_eu password = %q, want eu-secret", got["foghorn_eu"])
	}
	if got["foghorn_us"] != "us-secret" {
		t.Fatalf("foghorn_us password = %q, want us-secret", got["foghorn_us"])
	}
	if got["quartermaster"] != "shared-secret" {
		t.Fatalf("quartermaster password = %q, want shared-secret", got["quartermaster"])
	}
	if runtimeGot["foghorn_eu"] != "eu-database-runtime-secret" {
		t.Fatal("foghorn_eu runtime password did not use the cluster-scoped database override")
	}
	if runtimeGot["foghorn_us"] != "us-runtime-secret" {
		t.Fatal("foghorn_us runtime password did not use the cluster default")
	}
	for _, item := range items {
		if item["password"] == item["runtime_password"] {
			t.Fatalf("%s owner and runtime passwords are equal", item["name"])
		}
	}
}

func TestYugabyteRuntimePasswordMatchesServiceDSN(t *testing.T) {
	databases := []inventory.DatabaseConfig{{
		Name: "foghorn_eu", Owner: "foghorn_eu", RuntimeRole: "foghorn_eu_runtime",
	}}
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"yuga-1": {ExternalIP: "10.0.0.10"},
			"edge-1": {ExternalIP: "10.0.0.11", Cluster: "media-eu-1"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-eu-1": {Name: "Media EU"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled:   true,
				Engine:    "yugabyte",
				Port:      5433,
				Nodes:     []inventory.PostgresNode{{Host: "yuga-1", ID: 1}},
				Databases: databases,
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {Enabled: true, Deploy: "foghorn", Host: "edge-1", Cluster: "media-eu-1"},
		},
	}
	sharedEnv := map[string]string{
		"DATABASE_PASSWORD":                "shared-owner-secret",
		"DATABASE_RUNTIME_PASSWORD":        "shared-runtime-secret",
		"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": strings.Repeat("ab", 32),
		"MEDIA_AUTHORITY_TRUST_SET":        `{"test":"public"}`,
		"FOGHORN_STATE_ENCRYPTION_KEY":     strings.Repeat("cd", 32),
	}
	clusterEnvs := map[string]map[string]string{
		"media-eu-1": {
			"DATABASE_PASSWORD":                    "cluster-owner-secret",
			"DATABASE_RUNTIME_PASSWORD":            "cluster-runtime-secret",
			"POSTGRES_FOGHORN_EU_RUNTIME_PASSWORD": "cluster-database-runtime-secret",
		},
	}
	items := yugabyteDatabaseConfigsToMetadata(databases, manifest, sharedEnv, clusterEnvs, "shared-owner-secret")
	serviceEnv, err := buildServiceEnvVars(&orchestrator.Task{
		Name: "foghorn-eu@edge-1", Type: "foghorn", ServiceID: "foghorn-eu", Host: "edge-1", ClusterID: "media-eu-1", Phase: orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "", sharedEnv, clusterEnvs, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars: %v", err)
	}
	if got, want := items[0]["runtime_password"], serviceEnv["DATABASE_PASSWORD"]; got != want {
		t.Fatalf("provisioned runtime password differs from service password")
	}
	dsn, err := url.Parse(serviceEnv["DATABASE_URL"])
	if err != nil || dsn.User == nil {
		t.Fatal("service DSN is not parseable")
	}
	dsnPassword, hasPassword := dsn.User.Password()
	if dsn.User.Username() != "foghorn_eu_runtime" || !hasPassword || dsnPassword != items[0]["runtime_password"] {
		t.Fatalf("service DSN did not use the cluster-scoped per-database runtime credential")
	}
}

func TestYugabyteDatabaseMetadataExpandsClusterScopedServiceDatabase(t *testing.T) {
	manifest := &inventory.Manifest{
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {
				Enabled: true,
				Deploy:  "foghorn",
				Cluster: "media-eu-1",
			},
			"foghorn-us": {
				Enabled: true,
				Deploy:  "foghorn",
				Cluster: "media-us-1",
			},
		},
	}
	databases := expandedYugabyteDatabaseConfigs([]inventory.DatabaseConfig{
		{Name: "foghorn"},
		{Name: "quartermaster"},
	}, manifest)
	items := yugabyteDatabaseConfigsToMetadata(databases, manifest, map[string]string{
		"DATABASE_PASSWORD":         "shared-secret",
		"DATABASE_RUNTIME_PASSWORD": "shared-runtime-secret",
	}, map[string]map[string]string{
		"media-eu-1": {"DATABASE_PASSWORD": "eu-secret", "DATABASE_RUNTIME_PASSWORD": "eu-runtime-secret"},
		"media-us-1": {"DATABASE_PASSWORD": "us-secret", "DATABASE_RUNTIME_PASSWORD": "us-runtime-secret"},
	}, "shared-secret")

	got := map[string]string{}
	for _, item := range items {
		got[item["name"]] = item["password"]
	}
	if _, ok := got["foghorn"]; ok {
		t.Fatalf("logical foghorn database should expand to cluster databases, got base entry in %#v", items)
	}
	if got["foghorn_eu"] != "eu-secret" {
		t.Fatalf("foghorn_eu password = %q, want eu-secret", got["foghorn_eu"])
	}
	if got["foghorn_us"] != "us-secret" {
		t.Fatalf("foghorn_us password = %q, want us-secret", got["foghorn_us"])
	}
	if got["quartermaster"] != "shared-secret" {
		t.Fatalf("quartermaster password = %q, want shared-secret", got["quartermaster"])
	}
}

func TestBuildTaskConfigPostgresInstanceDoesNotInheritYugabyteSettings(t *testing.T) {
	manifest := &inventory.Manifest{
		Channel: "stable",
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Version: "2.25.1.0",
				Port:    5433,
				Nodes:   []inventory.PostgresNode{{Host: "yuga-eu-1", ID: 1}},
				Instances: []inventory.PostgresInstance{
					{
						Name:     "support",
						Host:     "central-eu-1",
						Port:     5432,
						Version:  "16",
						Password: "chatwoot-secret",
						Databases: []inventory.DatabaseConfig{
							{Name: "chatwoot", Owner: "chatwoot", RuntimeRole: "chatwoot_runtime"},
						},
					},
				},
			},
		},
	}
	task := &orchestrator.Task{
		Name:       "postgres@chatwoot",
		Type:       "postgres",
		ServiceID:  "postgres",
		InstanceID: "support",
		Host:       "central-eu-1",
		Phase:      orchestrator.PhaseInfrastructure,
	}

	config, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", map[string]string{
		"DATABASE_RUNTIME_PASSWORD":         "shared-runtime-secret",
		"POSTGRES_SUPPORT_RUNTIME_PASSWORD": "support-runtime-secret",
	}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}

	if config.Mode != "native" {
		t.Fatalf("postgres instance mode = %q, want native", config.Mode)
	}
	if config.Version != "16" {
		t.Fatalf("postgres instance version = %q, want 16", config.Version)
	}
	if config.Port != 5432 {
		t.Fatalf("postgres instance port = %d, want 5432", config.Port)
	}
	if got := config.Metadata["postgres_password"]; got != "chatwoot-secret" {
		t.Fatalf("postgres_password = %#v, want chatwoot-secret", got)
	}
	databases, ok := config.Metadata["databases"].([]map[string]string)
	if !ok || len(databases) != 1 {
		t.Fatalf("databases metadata = %#v, want one database", config.Metadata["databases"])
	}
	if databases[0]["name"] != "chatwoot" || databases[0]["owner"] != "chatwoot" {
		t.Fatalf("databases[0] = %#v, want chatwoot/chatwoot", databases[0])
	}
	if got := databases[0]["runtime_password"]; got != "support-runtime-secret" {
		t.Fatalf("databases[0] runtime_password = %q, want named-instance override", got)
	}
}

func TestBuildServiceEnvVarsDerivesAllChandlerInternalURLs(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"central-eu-1":  {ExternalIP: "10.0.0.10"},
			"regional-eu-1": {ExternalIP: "10.0.0.11"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {
				Enabled: true,
				Host:    "central-eu-1",
			},
			"chandler": {
				Enabled: true,
				Hosts:   []string{"central-eu-1", "regional-eu-1"},
				Port:    18020,
			},
		},
	}
	task := &orchestrator.Task{
		Name:      "foghorn",
		Type:      "foghorn",
		ServiceID: "foghorn",
		Host:      "central-eu-1",
		ClusterID: "cluster-a",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}

	want := "http://central-eu-1.internal:18020,http://regional-eu-1.internal:18020"
	if env["CHANDLER_INTERNAL_URL"] != want {
		t.Fatalf("expected all Chandler internal URLs, got %q", env["CHANDLER_INTERNAL_URL"])
	}
}

func TestBuildServiceEnvVarsDerivesOrderedGatewayMCPURLs(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+strings.Join([]string{
		"DATABASE_PASSWORD=test-db-pass",
		"GATEWAY_PUBLIC_URL=https://api.frameworks.network",
	}, "\n")+"\n")
	manifest := &inventory.Manifest{
		Profile:  "production",
		EnvFiles: []string{envFile},
		Clusters: map[string]inventory.ClusterConfig{
			"core-eu":     {Region: "eu-west"},
			"regional-eu": {Region: "eu-west"},
			"regional-us": {Region: "us-west"},
		},
		Hosts: map[string]inventory.Host{
			"central-1": {ExternalIP: "10.0.0.10", Cluster: "core-eu"},
			"z-eu":      {ExternalIP: "10.0.0.11", Cluster: "regional-eu"},
			"a-us":      {ExternalIP: "10.0.0.12", Cluster: "regional-us"},
			"yuga-1":    {ExternalIP: "10.0.0.13", Cluster: "core-eu"},
			"kafka-1":   {ExternalIP: "10.0.0.14", Cluster: "core-eu"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Enabled: true, Engine: "yugabyte", Port: 5433, Nodes: []inventory.PostgresNode{{Host: "yuga-1", ID: 1}}},
			Kafka:    &inventory.KafkaConfig{Enabled: true, Brokers: []inventory.KafkaBroker{{Host: "kafka-1", ID: 1, Port: 9092}}},
		},
		Services: map[string]inventory.ServiceConfig{
			"bridge-eu": {Enabled: true, Deploy: "bridge", Host: "z-eu"},
			"bridge-us": {Enabled: true, Deploy: "bridge", Host: "a-us"},
			"skipper":   {Enabled: true, Host: "central-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Name:      "skipper",
		Type:      "skipper",
		ServiceID: "skipper",
		Host:      "central-1",
		Phase:     orchestrator.PhaseApplications,
	}, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars skipper: %v", err)
	}

	want := "http://z-eu.internal:18000/mcp,http://a-us.internal:18000/mcp"
	if env["GATEWAY_MCP_URLS"] != want {
		t.Fatalf("GATEWAY_MCP_URLS = %q, want %q", env["GATEWAY_MCP_URLS"], want)
	}
	if env["GATEWAY_MCP_URL"] != "http://z-eu.internal:18000/mcp" {
		t.Fatalf("GATEWAY_MCP_URL = %q", env["GATEWAY_MCP_URL"])
	}
}

func TestBuildServiceEnvVarsCoversRuntimeEnvDependencies(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+strings.Join([]string{
		"DATABASE_PASSWORD=test-db-pass",
		"CLICKHOUSE_PASSWORD=test-ch-pass",
		"CHATWOOT_API_TOKEN=test-chatwoot-token",
		"CLOUDFLARE_API_TOKEN=test-cf-token",
		"CLOUDFLARE_ZONE_ID=test-zone",
		"CLOUDFLARE_ACCOUNT_ID=test-account",
		"ACME_EMAIL=ops@example.com",
		"GATEWAY_PUBLIC_URL=https://api.frameworks.network",
		"LIVEPEER_ETH_ACCT_ADDR=0xabc123",
		"LIVEPEER_ETH_KEYSTORE_B64=e30=",
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64=cm9vdA==",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64=aW50ZXJtZWRpYXRl",
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64=a2V5",
	}, "\n")+"\n")

	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		EnvFiles:   []string{envFile},
		Hosts: map[string]inventory.Host{
			"central-eu-1": {ExternalIP: "10.0.0.10", Roles: []string{"control"}},
			"yuga-eu-1":    {ExternalIP: "10.0.0.11", Roles: []string{"infrastructure"}},
			"kafka-eu-1":   {ExternalIP: "10.0.0.12", Roles: []string{"infrastructure"}},
			"ch-eu-1":      {ExternalIP: "10.0.0.13", Roles: []string{"infrastructure"}},
			"ch-read-1":    {ExternalIP: "10.0.0.14", Roles: []string{"infrastructure"}},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"core-central-primary": {Name: "Core Central Primary"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Port:    5433,
				Nodes:   []inventory.PostgresNode{{Host: "yuga-eu-1", ID: 1}},
			},
			ClickHouse: &inventory.ClickHouseConfig{
				Enabled:       true,
				Nodes:         []inventory.ClickHouseNode{{Host: "ch-eu-1", ID: 1}},
				ReadEndpoint:  "ch-read-1",
				WriteEndpoint: "ch-eu-1",
				Port:          9000,
			},
			Kafka: &inventory.KafkaConfig{
				Enabled:   true,
				ClusterID: "core-central-primary",
				Brokers:   []inventory.KafkaBroker{{Host: "kafka-eu-1", ID: 1, Port: 9092}},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"bridge":          {Enabled: true, Host: "central-eu-1"},
			"commodore":       {Enabled: true, Host: "central-eu-1"},
			"quartermaster":   {Enabled: true, Host: "central-eu-1"},
			"purser":          {Enabled: true, Host: "central-eu-1"},
			"periscope-query": {Enabled: true, Host: "central-eu-1"},
			"periscope-metering": {
				Enabled: true,
				Host:    "central-eu-1",
				Config: map[string]string{
					"METERING_SOURCE_ID":     "periscope-default",
					"METERING_SOURCE_REGION": "eu-west",
				},
			},
			"periscope-ingest": {Enabled: true, Host: "central-eu-1"},
			"decklog":          {Enabled: true, Host: "central-eu-1"},
			"signalman":        {Enabled: true, Host: "central-eu-1"},
			"navigator":        {Enabled: true, Host: "central-eu-1"},
			"lookout":          {Enabled: true, Host: "central-eu-1"},
			"chandler":         {Enabled: true, Host: "central-eu-1"},
			"foghorn":          {Enabled: true, Host: "central-eu-1"},
			"livepeer-gateway": {Enabled: true, Host: "central-eu-1", Cluster: "core-central-primary"},
			"deckhand":         {Enabled: true, Host: "central-eu-1"},
			"skipper":          {Enabled: true, Host: "central-eu-1"},
			"steward":          {Enabled: true, Host: "central-eu-1"},
			"chatwoot":         {Enabled: true, Host: "central-eu-1", Port: 18092},
			"listmonk":         {Enabled: true, Host: "central-eu-1", Port: 9001},
		},
	}

	sharedEnv := testLoadSharedEnv(t, manifest)
	runtimeData := map[string]any{"service_token": "runtime-service-token", "system_tenant_id": testSystemTenantID}
	cases := []struct {
		serviceID string
		want      map[string]string
		keys      []string
	}{
		{
			serviceID: "bridge",
			want: map[string]string{
				"COMMODORE_GRPC_ADDR":     "commodore.internal:19001",
				"PERISCOPE_GRPC_ADDR":     "periscope-query.internal:19004",
				"PURSER_GRPC_ADDR":        "purser.internal:19003",
				"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002",
				"SIGNALMAN_GRPC_ADDR":     "signalman.internal:19005",
				"DECKLOG_GRPC_ADDR":       "decklog.internal:18006",
				"SKIPPER_SPOKE_URL":       "http://skipper.internal:18018/mcp/spoke",
			},
			keys: []string{"SERVICE_TOKEN", "JWT_SECRET", "USAGE_HASH_SECRET", "GRPC_TLS_CA_PATH"},
		},
		{
			serviceID: "quartermaster",
			want: map[string]string{
				"NAVIGATOR_GRPC_ADDR": "navigator.internal:18011",
				"DECKLOG_GRPC_ADDR":   "decklog.internal:18006",
				"PURSER_GRPC_ADDR":    "purser.internal:19003",
			},
			keys: []string{"DATABASE_URL", "SERVICE_TOKEN", "JWT_SECRET", "GRPC_TLS_CA_PATH", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "commodore",
			want: map[string]string{
				"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002",
				"PURSER_GRPC_ADDR":        "purser.internal:19003",
				"DECKLOG_GRPC_ADDR":       "decklog.internal:18006",
				"LISTMONK_URL":            "http://central-eu-1.internal:9001",
			},
			keys: []string{"DATABASE_URL", "SERVICE_TOKEN", "JWT_SECRET", "PASSWORD_RESET_SECRET", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH", "LISTMONK_API_USERNAME", "LISTMONK_API_TOKEN"},
		},
		{
			serviceID: "purser",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002"},
			keys:      []string{"DATABASE_URL", "SERVICE_TOKEN", "JWT_SECRET", "USAGE_HASH_SECRET", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "navigator",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002", "DECKLOG_GRPC_ADDR": "decklog.internal:18006", "NAVIGATOR_GRPC_PORT": "18011", "NAVIGATOR_PORT": "18010"},
			keys:      []string{"DATABASE_URL", "SERVICE_TOKEN", "FIELD_ENCRYPTION_KEY", "BRAND_DOMAIN", "ACME_EMAIL", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ZONE_ID", "CLOUDFLARE_ACCOUNT_ID"},
		},
		{
			serviceID: "lookout",
			want: map[string]string{
				"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002",
				"DECKLOG_GRPC_ADDR":       "decklog.internal:18006",
				"LOOKOUT_PORT":            "18022",
				"LOOKOUT_GRPC_PORT":       "19008",
			},
			keys: []string{"DATABASE_URL", "SERVICE_TOKEN", "KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "periscope-query",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002"},
			keys:      []string{"DATABASE_URL", "CLICKHOUSE_ADDR", "CLICKHOUSE_DB", "CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD", "JWT_SECRET", "SERVICE_TOKEN", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "periscope-ingest",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002"},
			keys:      []string{"DATABASE_URL", "CLICKHOUSE_ADDR", "CLICKHOUSE_DB", "CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD", "KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "SERVICE_TOKEN"},
		},
		{
			serviceID: "periscope-metering",
			want: map[string]string{
				"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002",
				"METERING_SOURCE_ID":      "periscope-default",
				"METERING_SOURCE_REGION":  "eu-west",
				"CLICKHOUSE_ADDR":         "ch-eu-1.internal:9000",
			},
			keys: []string{"DATABASE_URL", "CLICKHOUSE_DB", "CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD", "KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "SERVICE_TOKEN"},
		},
		{
			serviceID: "decklog",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002", "DECKLOG_GRPC_ADDR": "decklog.internal:18006"},
			keys:      []string{"KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "SERVICE_TOKEN", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "signalman",
			want:      map[string]string{"QUARTERMASTER_GRPC_ADDR": "quartermaster.internal:19002", "DECKLOG_GRPC_ADDR": "decklog.internal:18006"},
			keys:      []string{"KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "SERVICE_TOKEN", "JWT_SECRET"},
		},
		{
			serviceID: "foghorn",
			want: map[string]string{
				"FOGHORN_INTERNAL_HTTP_BIND_ADDR": "127.0.0.1",
				"FOGHORN_INTERNAL_HTTP_PORT":      "18027",
				"FOGHORN_INTERNAL_GRPC_BIND_ADDR": ":18019",
				"FOGHORN_INTERNAL_GRPC_PORT":      "18019",
				"FOGHORN_EXTERNAL_GRPC_BIND_ADDR": ":18029",
				"CHANDLER_INTERNAL_URL":           "http://central-eu-1.internal:18020",
				"COMMODORE_GRPC_ADDR":             "commodore.internal:19001",
				"QUARTERMASTER_GRPC_ADDR":         "quartermaster.internal:19002",
				"NAVIGATOR_GRPC_ADDR":             "navigator.internal:18011",
			},
			keys: []string{"DATABASE_URL", "SERVICE_TOKEN", "DECKLOG_GRPC_ADDR", "PURSER_GRPC_ADDR", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "livepeer-gateway",
			want: map[string]string{
				"FRAMEWORKS_DECKLOG_GRPC_ADDR": "decklog.internal:18006",
				"FRAMEWORKS_DECKLOG_TLS_MODE":  "mtls",
			},
			keys: []string{"SERVICE_TOKEN", "GRPC_TLS_CA_PATH"},
		},
		{
			serviceID: "deckhand",
			want:      map[string]string{"CHATWOOT_HOST": "central-eu-1.internal", "CHATWOOT_PORT": "18092", "DECKLOG_GRPC_ADDR": "decklog.internal:18006"},
			keys:      []string{"SERVICE_TOKEN", "CHATWOOT_API_TOKEN", "QUARTERMASTER_GRPC_ADDR", "PURSER_GRPC_ADDR", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "skipper",
			want: map[string]string{
				"GATEWAY_MCP_URL":  "http://central-eu-1.internal:18000/mcp",
				"GATEWAY_MCP_URLS": "http://central-eu-1.internal:18000/mcp",
			},
			keys: []string{"DATABASE_URL", "KAFKA_BROKERS", "KAFKA_CLUSTER_ID", "GATEWAY_PUBLIC_URL", "GATEWAY_MCP_URL", "GATEWAY_MCP_URLS", "GRPC_TLS_CERT_PATH", "GRPC_TLS_KEY_PATH"},
		},
		{
			serviceID: "steward",
			want:      map[string]string{"LISTMONK_URL": "http://central-eu-1.internal:9001"},
			keys:      []string{"LISTMONK_API_USERNAME", "LISTMONK_API_TOKEN"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.serviceID, func(t *testing.T) {
			env, err := buildServiceEnvVars(&orchestrator.Task{
				Name:      tc.serviceID,
				Type:      tc.serviceID,
				ServiceID: tc.serviceID,
				Host:      "central-eu-1",
				ClusterID: "core-central-primary",
				Phase:     orchestrator.PhaseApplications,
			}, manifest, runtimeData, "", "", sharedEnv, nil, "native")
			if err != nil {
				t.Fatalf("buildServiceEnvVars returned error: %v", err)
			}
			for key, want := range tc.want {
				if want == "" {
					continue
				}
				if got := env[key]; got != want {
					t.Fatalf("%s = %q, want %q", key, got, want)
				}
			}
			for _, key := range tc.keys {
				if strings.TrimSpace(env[key]) == "" {
					t.Fatalf("expected %s to be populated", key)
				}
			}
			if missing := missingRequiredGeneratedEnv(manifest, tc.serviceID, env); len(missing) > 0 {
				t.Fatalf("generated runtime env missing: %v", missing)
			}
			for _, req := range topology.RequiredServiceEnv(tc.serviceID) {
				if req.TargetServiceID != "" && !manifestServiceEnabledForDeploy(manifest, req.TargetServiceID) {
					continue
				}
				value := strings.TrimSpace(env[req.EnvKey])
				if value == "" {
					t.Fatalf("expected generated runtime env %s to be populated", req.EnvKey)
				}
				if strings.Contains(req.EnvKey, "GRPC_ADDR") && !strings.Contains(value, ".internal:") {
					t.Fatalf("%s = %q, want rendered mesh address instead of binary fallback", req.EnvKey, value)
				}
				if strings.Contains(strings.ToUpper(req.EnvKey), "URL") && !strings.Contains(value, ".internal:") {
					t.Fatalf("%s = %q, want rendered mesh address instead of binary fallback", req.EnvKey, value)
				}
			}
		})
	}
}

func TestBuildServiceEnvVarsEscapesDatabaseURLPassword(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+"DATABASE_PASSWORD=pa:ss@/word?#%\n")
	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{envFile},
		Hosts: map[string]inventory.Host{
			"yuga-eu-1": {WireguardIP: "10.88.112.204"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Port:    5433,
				Nodes:   []inventory.PostgresNode{{Host: "yuga-eu-1", ID: 1}},
			},
		},
	}
	task := &orchestrator.Task{
		Name:      "quartermaster",
		Type:      "quartermaster",
		ServiceID: "quartermaster",
		Host:      "central-eu-1",
		Phase:     orchestrator.PhaseApplications,
	}

	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars returned error: %v", err)
	}
	parsed, err := url.Parse(env["DATABASE_URL"])
	if err != nil {
		t.Fatalf("DATABASE_URL should parse: %v", err)
	}
	password, _ := parsed.User.Password()
	if password != "pa:ss@/word?#%" {
		t.Fatalf("DATABASE_URL password was not preserved after URL parsing: %q", password)
	}
	if parsed.User.Username() != "quartermaster" {
		t.Fatalf("expected service database user, got %q", parsed.User.Username())
	}
	if parsed.Host != "yuga-eu-1.internal:5433" {
		t.Fatalf("expected mesh host in DATABASE_URL, got %q", parsed.Host)
	}
}

func TestBuildServiceEnvVarsUsesCatalogDeclaredSharedPeriscopeDatabase(t *testing.T) {
	envFile := writeTestEnvFile(t, testSharedSecrets+"DATABASE_PASSWORD=periscope-pass\n")
	manifest := &inventory.Manifest{
		Profile:  "dev",
		EnvFiles: []string{envFile},
		Hosts: map[string]inventory.Host{
			"central-eu-1": {WireguardIP: "10.88.0.10"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Host:    "central-eu-1",
				Port:    5432,
			},
		},
	}
	for _, serviceID := range []string{"periscope-ingest", "periscope-query", "periscope-metering"} {
		t.Run(serviceID, func(t *testing.T) {
			task := &orchestrator.Task{
				Name: serviceID, Type: serviceID, ServiceID: serviceID,
				Host: "central-eu-1", Phase: orchestrator.PhaseApplications,
			}
			env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
			if err != nil {
				t.Fatalf("buildServiceEnvVars returned error: %v", err)
			}
			parsed, err := url.Parse(env["DATABASE_URL"])
			if err != nil {
				t.Fatalf("DATABASE_URL should parse: %v", err)
			}
			if got := parsed.User.Username(); got != "periscope" {
				t.Fatalf("expected catalog database user periscope, got %q", got)
			}
			if got := strings.TrimPrefix(parsed.Path, "/"); got != "periscope" {
				t.Fatalf("expected catalog database name periscope, got %q", got)
			}
		})
	}
}

func TestBuildTaskConfigKafkaUsesMeshControllerQuorumAddresses(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"central-eu-1":      {ExternalIP: "136.144.189.92", WireguardIP: "10.88.0.10", Roles: []string{"control"}},
			"regional-eu-1":     {ExternalIP: "91.99.189.88", WireguardIP: "10.88.0.11", Roles: []string{"data"}},
			"frameworks-us-ctl": {ExternalIP: "5.161.86.203", WireguardIP: "10.88.0.12", Roles: []string{"data"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled: true,
				Version: "4.2.0",
				Controllers: []inventory.KafkaController{
					{Host: "central-eu-1", ID: 100, Port: 9093, DirID: "dir-a"},
					{Host: "regional-eu-1", ID: 101, Port: 9093, DirID: "dir-b"},
					{Host: "frameworks-us-ctl", ID: 102, Port: 9093, DirID: "dir-c"},
				},
				Brokers: []inventory.KafkaBroker{
					{Host: "central-eu-1", ID: 1, Port: 9092},
					{Host: "regional-eu-1", ID: 2, Port: 9092},
					{Host: "frameworks-us-ctl", ID: 3, Port: 9092},
				},
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer": {Enabled: true},
		},
	}
	task := &orchestrator.Task{
		Name:       "kafka-broker-2",
		Type:       "kafka",
		ServiceID:  "kafka",
		InstanceID: "2",
		Host:       "regional-eu-1",
		Phase:      orchestrator.PhaseInfrastructure,
	}

	config, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}

	got, _ := config.Metadata["controller_quorum_voters"].(string)
	want := "100@10.88.0.10:9093,101@10.88.0.11:9093,102@10.88.0.12:9093"
	if got != want {
		t.Fatalf("expected controller_quorum_voters %q, got %q", want, got)
	}

	controllers, ok := config.Metadata["controllers"].([]map[string]any)
	if !ok || len(controllers) != 3 {
		t.Fatalf("expected 3 controller metadata entries, got %#v", config.Metadata["controllers"])
	}
	if host, _ := controllers[2]["host"].(string); host != "10.88.0.12" {
		t.Fatalf("expected third controller host to use mesh IP, got %q", host)
	}

	controllerTask := &orchestrator.Task{
		Name:       "kafka-controller-101",
		Type:       "kafka-controller",
		ServiceID:  "kafka-controller",
		InstanceID: "101",
		Host:       "regional-eu-1",
		Phase:      orchestrator.PhaseInfrastructure,
	}
	controllerConfig, err := buildTaskConfig(controllerTask, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig for controller returned error: %v", err)
	}
	if got, _ := controllerConfig.Metadata["bind_host"].(string); got != "10.88.0.11" {
		t.Fatalf("expected controller bind_host to use mesh IP, got %q", got)
	}
}

func TestInfrastructureInitializeDeferralIncludesKafka(t *testing.T) {
	for _, taskType := range []string{"yugabyte", "kafka", "kafka-controller", "kafka-mirrormaker"} {
		if !deferInfrastructureInitialize(taskType) {
			t.Fatalf("expected %s initialization to be deferred", taskType)
		}
	}
	if deferInfrastructureInitialize("clickhouse") {
		t.Fatal("did not expect clickhouse initialization to be deferred")
	}
}

func TestPostgresInitializeDoesNotTrustCheckMode(t *testing.T) {
	if infrastructureInitializePrecheckReliable("postgres") {
		t.Fatal("postgres init check mode skips database mutations and cannot prove initialized state")
	}
	if !infrastructureInitializePrecheckReliable("clickhouse") {
		t.Fatal("clickhouse should retain its initialize no-op precheck")
	}
}

func TestKafkaBrokerRegistrationLagDetection(t *testing.T) {
	err := errors.New("org.apache.kafka.common.errors.InvalidReplicationFactorException: Unable to replicate the partition 3 time(s): The target replication factor of 3 cannot be reached because only 2 broker(s) are registered")
	if !isKafkaBrokerRegistrationLag(err) {
		t.Fatal("expected broker registration lag error to be retryable")
	}
	if isKafkaBrokerRegistrationLag(errors.New("some other kafka error")) {
		t.Fatal("unexpected retry classification for unrelated error")
	}
	if n, ok := kafkaRegisteredBrokers(err); !ok || n != 2 {
		t.Fatalf("registered brokers = %d, %v; want 2 so the retries end once registration stops growing", n, ok)
	}
	if _, ok := kafkaRegisteredBrokers(errors.New("some other kafka error")); ok {
		t.Fatal("an unrelated error reported a broker count")
	}
}

func TestBuildTaskConfigKafkaMirrorMakerRendersLinksIntoWorkerRegion(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {WireguardIP: "10.88.0.11", Labels: map[string]string{"region": "eu-west"}},
			"regional-eu-2": {WireguardIP: "10.88.0.12", Labels: map[string]string{"region": "eu-west"}},
			"regional-eu-3": {WireguardIP: "10.88.0.13", Labels: map[string]string{"region": "eu-west"}},
			"regional-us-1": {WireguardIP: "10.88.1.11", Labels: map[string]string{"region": "us-east"}},
			"regional-us-2": {WireguardIP: "10.88.1.12", Labels: map[string]string{"region": "us-east"}},
			"regional-us-3": {WireguardIP: "10.88.1.13", Labels: map[string]string{"region": "us-east"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled: true,
				Version: "4.2.0",
				Brokers: []inventory.KafkaBroker{
					{Host: "regional-eu-1", ID: 1, Port: 9092},
					{Host: "regional-eu-2", ID: 2, Port: 9092},
					{Host: "regional-eu-3", ID: 3, Port: 9092},
				},
				Regional: []inventory.RegionalKafkaCluster{
					{
						RegionID: "us-east",
						Brokers: []inventory.KafkaBroker{
							{Host: "regional-us-1", ID: 11, Port: 9092},
							{Host: "regional-us-2", ID: 12, Port: 9092},
							{Host: "regional-us-3", ID: 13, Port: 9092},
						},
					},
				},
				MirrorMaker: &inventory.KafkaMirrorMakerConfig{
					Enabled:   true,
					TaskCount: 2,
					Links: []inventory.KafkaMirrorLink{
						{Source: "us-east", Target: "eu-west", Hosts: []string{"regional-eu-1", "regional-eu-2"}},
						{Source: "eu-west", Target: "us-east", Hosts: []string{"regional-us-1", "regional-us-2", "regional-us-3"}, TaskCount: 3},
					},
				},
			},
		},
	}
	buildFor := func(host string) (map[string]any, error) {
		task := &orchestrator.Task{
			Name:      "kafka-mirrormaker-" + host,
			Type:      "kafka-mirrormaker",
			ServiceID: "kafka-mirrormaker",
			Host:      host,
			Phase:     orchestrator.PhaseInfrastructure,
		}
		config, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
		return config.Metadata, err
	}

	eu, err := buildFor("regional-eu-1")
	if err != nil {
		t.Fatalf("buildTaskConfig eu worker: %v", err)
	}
	if eu["target"].(map[string]any)["alias"] != "eu-west" || eu["local_cluster_alias"] != "eu-west" {
		t.Fatalf("eu worker target = %v local = %v, want eu-west", eu["target"], eu["local_cluster_alias"])
	}
	euSources := eu["sources"].([]map[string]any)
	if len(euSources) != 1 || euSources[0]["alias"] != "us-east" {
		t.Fatalf("eu worker sources = %#v, want one us-east source", euSources)
	}
	if euSources[0]["bootstrap_servers"] != "10.88.1.11:9092,10.88.1.12:9092,10.88.1.13:9092" {
		t.Fatalf("eu worker source bootstrap_servers = %v", euSources[0]["bootstrap_servers"])
	}
	if euSources[0]["topics"] != strings.Join(topology.RegionalToAggregatorTopics(), ",") {
		t.Fatalf("link into aggregator topics = %v, want durable set", euSources[0]["topics"])
	}
	if euSources[0]["emit_checkpoints"] != true || euSources[0]["tasks_max"] != 2 {
		t.Fatalf("link into aggregator checkpoints = %v tasks_max = %v, want true/2", euSources[0]["emit_checkpoints"], euSources[0]["tasks_max"])
	}
	if eu["exclude_pattern"] != `^(eu-west|us-east)\..*` {
		t.Fatalf("exclude_pattern = %v", eu["exclude_pattern"])
	}

	us, err := buildFor("regional-us-2")
	if err != nil {
		t.Fatalf("buildTaskConfig us worker: %v", err)
	}
	if us["local_cluster_alias"] != "us-east" {
		t.Fatalf("us worker local_cluster_alias = %v, want us-east", us["local_cluster_alias"])
	}
	usSources := us["sources"].([]map[string]any)
	if len(usSources) != 1 || usSources[0]["alias"] != "eu-west" {
		t.Fatalf("us worker sources = %#v, want one eu-west source", usSources)
	}
	if usSources[0]["topics"] != strings.Join(topology.AggregatorToRegionalTopics(), ",") {
		t.Fatalf("link out of aggregator topics = %v, want realtime set", usSources[0]["topics"])
	}
	if usSources[0]["emit_checkpoints"] != false || usSources[0]["tasks_max"] != 3 {
		t.Fatalf("link out of aggregator checkpoints = %v tasks_max = %v, want false/3", usSources[0]["emit_checkpoints"], usSources[0]["tasks_max"])
	}

	if _, err := buildFor("regional-eu-3"); err == nil || !strings.Contains(err.Error(), "not a worker for any link") {
		t.Fatalf("host outside every link error = %v, want not-a-worker error", err)
	}
}

// threeRegionMirrorLinks is the full mesh MirrorMaker2 requires for the
// EU (aggregator) + US + AP-south topology, with workers in each target region.
func threeRegionMirrorLinks() []inventory.KafkaMirrorLink {
	workers := map[string][]string{
		"eu-west":  {"regional-eu-1", "regional-eu-2"},
		"us-east":  {"regional-us-1"},
		"ap-south": {"regional-ap-1"},
	}
	regions := []string{"eu-west", "us-east", "ap-south"}
	var links []inventory.KafkaMirrorLink
	for _, source := range regions {
		for _, target := range regions {
			if source != target {
				links = append(links, inventory.KafkaMirrorLink{Source: source, Target: target, Hosts: workers[target]})
			}
		}
	}
	return links
}

// TestBuildTaskConfigKafkaMirrorMakerThreeRegionTopology verifies each worker
// replicates every other region into its own: durable topics into the
// aggregator, realtime topics into regional clusters, and one exclude rule that
// keeps mirrored copies from being re-replicated.
func TestBuildTaskConfigKafkaMirrorMakerThreeRegionTopology(t *testing.T) {
	manifest := threeRegionKafkaManifest()
	manifest.Infrastructure.Kafka.MirrorMaker = &inventory.KafkaMirrorMakerConfig{
		Enabled:   true,
		TaskCount: 2,
		Links:     threeRegionMirrorLinks(),
	}

	sourcesFor := func(host string) (map[string]any, map[string]map[string]any) {
		task := &orchestrator.Task{
			Name:      "kafka-mirrormaker-" + host,
			Type:      "kafka-mirrormaker",
			ServiceID: "kafka-mirrormaker",
			Host:      host,
			Phase:     orchestrator.PhaseInfrastructure,
		}
		config, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
		if err != nil {
			t.Fatalf("buildTaskConfig %s: %v", host, err)
		}
		byAlias := map[string]map[string]any{}
		for _, src := range config.Metadata["sources"].([]map[string]any) {
			byAlias[src["alias"].(string)] = src
		}
		return config.Metadata, byAlias
	}

	eu, euSources := sourcesFor("regional-eu-1")
	if eu["local_cluster_alias"] != "eu-west" || len(euSources) != 2 || euSources["us-east"] == nil || euSources["ap-south"] == nil {
		t.Fatalf("eu worker local = %v sources = %#v, want us-east and ap-south into eu-west", eu["local_cluster_alias"], euSources)
	}
	for alias, src := range euSources {
		if src["topics"] != strings.Join(topology.RegionalToAggregatorTopics(), ",") || src["emit_checkpoints"] != true {
			t.Fatalf("link %s->eu-west topics = %v checkpoints = %v, want durable set with checkpoints", alias, src["topics"], src["emit_checkpoints"])
		}
	}

	ap, apSources := sourcesFor("regional-ap-1")
	if ap["local_cluster_alias"] != "ap-south" || len(apSources) != 2 || apSources["eu-west"] == nil || apSources["us-east"] == nil {
		t.Fatalf("ap worker local = %v sources = %#v, want eu-west and us-east into ap-south", ap["local_cluster_alias"], apSources)
	}
	for alias, src := range apSources {
		if src["topics"] != strings.Join(topology.AggregatorToRegionalTopics(), ",") || src["emit_checkpoints"] != false {
			t.Fatalf("link %s->ap-south topics = %v checkpoints = %v, want realtime set without checkpoints", alias, src["topics"], src["emit_checkpoints"])
		}
	}
	if ap["exclude_pattern"] != `^(ap-south|eu-west|us-east)\..*` {
		t.Fatalf("exclude_pattern = %v", ap["exclude_pattern"])
	}
}

func TestBuildServiceEnvVarsDerivesMirrorPrefixesFromLinksIntoBoundKafka(t *testing.T) {
	manifest := &inventory.Manifest{
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {WireguardIP: "10.88.0.11", Labels: map[string]string{"region": "eu-west"}},
			"regional-us-1": {WireguardIP: "10.88.1.11", Labels: map[string]string{"region": "us-east"}},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-eu-1": {Region: "eu-west"},
			"media-us-1": {Region: "us-east"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled:   true,
				ClusterID: "eu-kafka",
				Brokers:   []inventory.KafkaBroker{{Host: "regional-eu-1", ID: 1, Port: 9092}},
				Regional: []inventory.RegionalKafkaCluster{
					{
						RegionID:  "us-east",
						ClusterID: "us-kafka",
						Brokers:   []inventory.KafkaBroker{{Host: "regional-us-1", ID: 11, Port: 9092}},
					},
				},
				MirrorMaker: &inventory.KafkaMirrorMakerConfig{
					Enabled: true,
					Links: []inventory.KafkaMirrorLink{
						{Source: "us-east", Target: "eu-west", Hosts: []string{"regional-eu-1"}},
						{Source: "eu-west", Target: "us-east", Hosts: []string{"regional-us-1"}},
					},
				},
			},
		},
	}
	prefixesFor := func(serviceType, host, cluster string) string {
		t.Helper()
		task := &orchestrator.Task{Type: serviceType, ServiceID: serviceType, Host: host, ClusterID: cluster}
		shared := testLoadSharedEnv(t, manifest)
		shared["NETWORK_OBSERVER_SECRET"] = "test-network-observer-secret"
		env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", shared, nil, "native")
		if err != nil {
			t.Fatalf("buildServiceEnvVars %s on %s: %v", serviceType, host, err)
		}
		return env["MIRROR_REGION_PREFIXES"]
	}

	for _, tc := range []struct {
		service, host, cluster, want string
	}{
		{"periscope-ingest", "regional-eu-1", "media-eu-1", "us-east"},
		{"signalman", "regional-eu-1", "media-eu-1", "us-east"},
		{"signalman", "regional-us-1", "media-us-1", "eu-west"},
		{"network-observer", "regional-eu-1", "media-eu-1", "us-east"},
		{"decklog", "regional-us-1", "media-us-1", ""},
	} {
		if got := prefixesFor(tc.service, tc.host, tc.cluster); got != tc.want {
			t.Fatalf("%s on %s MIRROR_REGION_PREFIXES = %q, want %q", tc.service, tc.host, got, tc.want)
		}
	}

	manifest.Infrastructure.Kafka.MirrorMaker.Enabled = false
	if got := prefixesFor("signalman", "regional-us-1", "media-us-1"); got != "" {
		t.Fatalf("signalman prefixes with MirrorMaker disabled = %q, want empty", got)
	}
}

func TestBuildServiceEnvVarsSelectsKafkaFromHostRegionForGenericRegionalService(t *testing.T) {
	manifest := &inventory.Manifest{
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {WireguardIP: "10.88.0.11", Labels: map[string]string{"region": "eu-west"}},
			"regional-us-1": {WireguardIP: "10.88.1.11", Labels: map[string]string{"region": "us-east"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled:   true,
				ClusterID: "eu-kafka",
				Brokers:   []inventory.KafkaBroker{{Host: "regional-eu-1", ID: 1, Port: 9092}},
				Regional: []inventory.RegionalKafkaCluster{
					{
						RegionID:  "us-east",
						ClusterID: "us-kafka",
						Brokers:   []inventory.KafkaBroker{{Host: "regional-us-1", ID: 11, Port: 9092}},
					},
				},
			},
		},
	}

	usDecklog := &orchestrator.Task{Type: "decklog", ServiceID: "decklog", Host: "regional-us-1"}
	usEnv, err := buildServiceEnvVars(usDecklog, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars us decklog: %v", err)
	}
	if usEnv["KAFKA_BROKERS"] != "regional-us-1.internal:9092" {
		t.Fatalf("us KAFKA_BROKERS = %q, want regional US broker", usEnv["KAFKA_BROKERS"])
	}
	if usEnv["KAFKA_CLUSTER_ID"] != "us-kafka" {
		t.Fatalf("us KAFKA_CLUSTER_ID = %q, want us-kafka", usEnv["KAFKA_CLUSTER_ID"])
	}

	euDecklog := &orchestrator.Task{Type: "decklog", ServiceID: "decklog", Host: "regional-eu-1"}
	euEnv, err := buildServiceEnvVars(euDecklog, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars eu decklog: %v", err)
	}
	if euEnv["KAFKA_BROKERS"] != "regional-eu-1.internal:9092" {
		t.Fatalf("eu KAFKA_BROKERS = %q, want regional EU broker", euEnv["KAFKA_BROKERS"])
	}
	if euEnv["KAFKA_CLUSTER_ID"] != "eu-kafka" {
		t.Fatalf("eu KAFKA_CLUSTER_ID = %q, want eu-kafka", euEnv["KAFKA_CLUSTER_ID"])
	}
}

func TestBuildTaskConfigSetsObservabilityComponent(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.10"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmagent": {
				Enabled: true,
				Mode:    "native",
				Host:    "core-1",
			},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "vmagent",
		Type:      "vmagent",
		ServiceID: "vmagent",
		Host:      "core-1",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	if got := cfg.Metadata["component"]; got != "vmagent" {
		t.Fatalf("component = %v, want vmagent", got)
	}
	if got := cfg.Metadata["service_name"]; got != "vmagent" {
		t.Fatalf("service_name = %v, want vmagent", got)
	}
}

func TestBuildVMAgentScrapeTargetsUsesDeployAlias(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu": {
				Enabled: true,
				Deploy:  "foghorn",
				Host:    "regional-eu-1",
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "regional-eu-1")
	target := findScrapeTarget(t, targets, "foghorn-eu", "127.0.0.1:18008")
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
	labels := scrapeTargetLabels(t, target)
	if got := labels["frameworks_service"]; got != "foghorn" {
		t.Fatalf("frameworks_service = %q, want foghorn", got)
	}
	if got := labels["frameworks_instance"]; got != "foghorn-eu" {
		t.Fatalf("frameworks_instance = %q, want foghorn-eu", got)
	}
}

func TestBuildVMAgentScrapeTargetsIncludesPeriscopeMetering(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"central-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"periscope-metering": {
				Enabled: true,
				Host:    "central-eu-1",
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "central-eu-1")
	target := findScrapeTarget(t, targets, "periscope-metering", "127.0.0.1:18021")
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
}

func TestBuildVMAgentScrapeTargetsIncludesVMAUTH(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {
				Enabled: true,
				Host:    "regional-eu-1",
				Port:    8427,
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "regional-eu-1")
	target := findScrapeTarget(t, targets, "vmauth", "127.0.0.1:8427")
	labels := scrapeTargetLabels(t, target)
	if got := labels["frameworks_source"]; got != "observability" {
		t.Fatalf("frameworks_source = %q, want observability", got)
	}
}

func TestBuildVMAgentScrapeTargetsIncludesKafkaMirrorMakerJMXExporter(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10", Labels: map[string]string{"region": "eu-west"}},
			"regional-us-1": {ExternalIP: "10.0.1.10", Labels: map[string]string{"region": "us-east"}},
			"central-eu-1":  {ExternalIP: "10.0.0.20", Labels: map[string]string{"region": "eu-west"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled: true,
				MirrorMaker: &inventory.KafkaMirrorMakerConfig{
					Enabled: true,
					Links: []inventory.KafkaMirrorLink{
						{Source: "us-east", Target: "eu-west", Hosts: []string{"regional-eu-1"}},
						{Source: "eu-west", Target: "us-east", Hosts: []string{"regional-us-1"}},
					},
				},
			},
		},
	}

	for _, worker := range []string{"regional-eu-1", "regional-us-1"} {
		targets := buildVMAgentScrapeTargets(manifest, worker)
		target := findScrapeTarget(t, targets, "kafka-mirrormaker", "127.0.0.1:9404")
		labels := scrapeTargetLabels(t, target)
		if got := labels["frameworks_service"]; got != "kafka-mirrormaker" {
			t.Fatalf("%s frameworks_service = %q, want kafka-mirrormaker", worker, got)
		}
		if got := labels["node_id"]; got != worker {
			t.Fatalf("%s node_id = %q, want %s", worker, got, worker)
		}
	}
	for _, target := range buildVMAgentScrapeTargets(manifest, "central-eu-1") {
		if target["job_name"] == "kafka-mirrormaker" {
			t.Fatalf("central-eu-1 is not an MM2 worker but got a kafka-mirrormaker scrape target: %#v", target)
		}
	}
}

func TestBuildTaskConfigVMAgentStampsRegionAndClusterExternalLabels(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-us-1": {ExternalIP: "10.0.1.10", Cluster: "regional-us-primary", Labels: map[string]string{"region": "us-east"}},
			"central-eu-1":  {ExternalIP: "10.0.0.20", Cluster: "core-central-primary"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"regional-us-primary":  {Name: "Regional US", Region: "us-east"},
			"core-central-primary": {Name: "Core", Region: "eu-west"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmagent": {Enabled: true, Mode: "native", Hosts: []string{"regional-us-1", "central-eu-1"}},
		},
	}
	for host, want := range map[string]map[string]string{
		"regional-us-1": {"region": "us-east", "cluster": "regional-us-primary"},
		// No region host label: the region comes from the host's cluster.
		"central-eu-1": {"region": "eu-west", "cluster": "core-central-primary"},
	} {
		cfg, err := buildTaskConfig(&orchestrator.Task{
			Name:       "vmagent@" + host,
			Type:       "vmagent",
			ServiceID:  "vmagent",
			InstanceID: host,
			Host:       host,
			Phase:      orchestrator.PhaseInterfaces,
		}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
		if err != nil {
			t.Fatalf("buildTaskConfig %s: %v", host, err)
		}
		if got := cfg.Metadata["external_labels"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s external_labels = %#v, want %#v", host, got, want)
		}
	}
}

func TestBuildServiceEnvVarsVMAlertTargetsVictoriaMetricsAndAlertmanager(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-1": {ExternalIP: "10.0.0.10"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {Enabled: true, Host: "central-1", Port: 8428},
			"alertmanager":    {Enabled: true, Host: "central-1", Port: 19093},
			"vmalert":         {Enabled: true, Host: "central-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Type:      "vmalert",
		ServiceID: "vmalert",
		Host:      "central-1",
	}, manifest, map[string]any{}, "", "", nil, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars vmalert: %v", err)
	}
	if got := env["VMALERT_DATASOURCE_URL"]; got != "http://victoriametrics.internal:8428" {
		t.Fatalf("VMALERT_DATASOURCE_URL = %q, want the VictoriaMetrics base URL", got)
	}
	if got := env["VMALERT_NOTIFIER_URL"]; got != "http://alertmanager.internal:19093" {
		t.Fatalf("VMALERT_NOTIFIER_URL = %q, want the manifest Alertmanager port", got)
	}
}

func TestBuildServiceEnvVarsAlertmanagerTargetsLookoutWebhook(t *testing.T) {
	sharedEnv := metricsAuthSharedEnv(t)
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"lookout": {Enabled: true, Host: "central-1", Port: 18022},
		},
		Observability: map[string]inventory.ServiceConfig{
			"alertmanager": {Enabled: true, Host: "central-1"},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Type:      "alertmanager",
		ServiceID: "alertmanager",
		Host:      "central-1",
	}, manifest, map[string]any{}, "", "", sharedEnv, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars alertmanager: %v", err)
	}
	if got := env["ALERTMANAGER_LOOKOUT_URL"]; got != "http://lookout.internal:18022/v1/alertmanager" {
		t.Fatalf("ALERTMANAGER_LOOKOUT_URL = %q, want the Lookout webhook endpoint", got)
	}

	delete(manifest.Services, "lookout")
	env, err = buildServiceEnvVars(&orchestrator.Task{
		Type:      "alertmanager",
		ServiceID: "alertmanager",
		Host:      "central-1",
	}, manifest, map[string]any{}, "", "", sharedEnv, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars alertmanager without lookout: %v", err)
	}
	if got, ok := env["ALERTMANAGER_LOOKOUT_URL"]; ok {
		t.Fatalf("ALERTMANAGER_LOOKOUT_URL = %q without a Lookout service; the role assert must reject the host instead", got)
	}
}

func TestPrivateerSeedDNSResolvesAlertingAliasesOnVMAlertHost(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"central-1": {WireguardIP: "10.88.0.10", WireguardPublicKey: "central-key"},
			"ops-1":     {WireguardIP: "10.88.0.30", WireguardPublicKey: "ops-key"},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer": {Enabled: true, Hosts: []string{"central-1", "ops-1"}},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {Enabled: true, Host: "central-1"},
			"alertmanager":    {Enabled: true, Host: "central-1"},
			"vmalert":         {Enabled: true, Host: "ops-1"},
		},
	}

	dns := buildPrivateerSeedDNS(manifest, "ops-1")
	if got, want := dns["victoriametrics"], []string{"10.88.0.10"}; !slices.Equal(got, want) {
		t.Fatalf("victoriametrics DNS = %v, want %v", got, want)
	}
	if got, want := dns["alertmanager"], []string{"10.88.0.10"}; !slices.Equal(got, want) {
		t.Fatalf("alertmanager DNS = %v, want %v", got, want)
	}
}

func TestBuildVMAgentScrapeTargetsIncludesYugabyte(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"yuga-1": {ExternalIP: "10.0.0.10"},
			"yuga-2": {ExternalIP: "10.0.0.11"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Nodes: []inventory.PostgresNode{
					{Host: "yuga-1", ID: 1},
					{Host: "yuga-2", ID: 2},
				},
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "yuga-1")
	assertUniqueScrapeJobNames(t, targets)
	master := findScrapeTarget(t, targets, "yugabyte-master", "yuga-1.internal:7000")
	if got := master["path"]; got != "/prometheus-metrics" {
		t.Fatalf("master path = %v, want /prometheus-metrics", got)
	}
	if got := scrapeTargetLabels(t, master)["port"]; got != "master" {
		t.Fatalf("master port label = %q, want master", got)
	}
	// The tserver is the only source of per-table Raft leadership, so it is
	// scraped, restricted to the series the alert rules read: the unfiltered
	// endpoint returns tens of MB per scrape.
	tserver := findScrapeTarget(t, targets, "yugabyte-tserver", "yuga-1.internal:11000")
	if got := tserver["path"]; got != "/prometheus-metrics" {
		t.Fatalf("tserver path = %v, want /prometheus-metrics", got)
	}
	if got := scrapeTargetLabels(t, tserver)["port"]; got != "tserver" {
		t.Fatalf("tserver port label = %q, want tserver", got)
	}
	params, ok := tserver["params"].(map[string][]string)
	if !ok {
		t.Fatalf("tserver params = %#v, want a metrics filter", tserver["params"])
	}
	got := params["metrics"]
	if len(got) != 1 {
		t.Fatalf("tserver metrics filter = %v, want one comma-separated list", got)
	}
	for _, metric := range []string{"is_raft_leader", "follower_lag_ms"} {
		if !slices.Contains(strings.Split(got[0], ","), metric) {
			t.Fatalf("tserver metrics filter = %v, want %s", got, metric)
		}
	}
	// YugabyteTabletLeaderless weighs the replicas that hear no leader plus
	// the universe's missing tservers against a Raft majority, per universe.
	labels := scrapeTargetLabels(t, tserver)
	if labels["yb_universe"] != inventory.PrimaryDatabaseDeployment || labels["yb_replication_factor"] != "2" || labels["yb_tservers"] != "2" {
		t.Fatalf("tserver labels = %v, want yb_universe=%s yb_replication_factor=2 yb_tservers=2", labels, inventory.PrimaryDatabaseDeployment)
	}
	if got := scrapeTargetLabels(t, master)["yb_universe"]; got != inventory.PrimaryDatabaseDeployment {
		t.Fatalf("master yb_universe label = %q, want %s", got, inventory.PrimaryDatabaseDeployment)
	}
	if got := params["show_help"]; !slices.Equal(got, []string{"false"}) {
		t.Fatalf("tserver show_help = %v, want false", got)
	}
}

// Host, Kafka quorum, Redis and Postgres health only reach the alert rules
// through these scrapes; staging lost its KRaft quorum repeatedly with no
// alert because none of them existed.
func TestBuildVMAgentScrapeTargetsCoverHostAndDataTiers(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"data-1": {ExternalIP: "10.0.0.10"},
			"data-2": {ExternalIP: "10.0.0.11"},
			"core-1": {ExternalIP: "10.0.0.20"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Nodes:   []inventory.PostgresNode{{Host: "data-1", ID: 1}},
				Instances: []inventory.PostgresInstance{
					{Name: "support", Host: "core-1", Port: 5432},
				},
			},
			Kafka: &inventory.KafkaConfig{
				Enabled:     true,
				RegionID:    "eu-west",
				Brokers:     []inventory.KafkaBroker{{Host: "data-1", ID: 1, Port: 9092}},
				Controllers: []inventory.KafkaController{{Host: "data-1", ID: 101, Port: 9093}},
				Regional: []inventory.RegionalKafkaCluster{{
					RegionID:    "us-east",
					Brokers:     []inventory.KafkaBroker{{Host: "data-2", ID: 11, Port: 9092}},
					Controllers: []inventory.KafkaController{{Host: "data-2", ID: 201, Port: 9093}},
				}},
			},
			Redis: &inventory.RedisConfig{
				Enabled: true,
				Mode:    "native",
				Instances: []inventory.RedisInstance{
					{Name: "foghorn", Mode: "sentinel", Host: "data-1", ReplicaHosts: []string{"data-2"}, Port: 6379, Cluster: "media-eu"},
					{Name: "chatwoot", Host: "core-1", Port: 6380},
				},
			},
		},
	}

	data1 := buildVMAgentScrapeTargets(manifest, "data-1")
	assertUniqueScrapeJobNames(t, data1)
	node := findScrapeTarget(t, data1, "node-exporter", "127.0.0.1:9110")
	if got := scrapeTargetLabels(t, node)["node_id"]; got != "data-1" {
		t.Fatalf("node-exporter node_id = %q, want data-1", got)
	}
	broker := findScrapeTarget(t, data1, "kafka-broker", "127.0.0.1:9405")
	if got := scrapeTargetLabels(t, broker)["kafka_region"]; got != "eu-west" {
		t.Fatalf("broker kafka_region = %q, want eu-west", got)
	}
	findScrapeTarget(t, data1, "kafka-controller", "127.0.0.1:9406")
	redis := findScrapeTarget(t, data1, "redis-foghorn", "127.0.0.1:16379")
	if got := scrapeTargetLabels(t, redis)["redis_cluster"]; got != "media-eu" {
		t.Fatalf("redis redis_cluster = %q, want media-eu", got)
	}

	data2 := buildVMAgentScrapeTargets(manifest, "data-2")
	if got := scrapeTargetLabels(t, findScrapeTarget(t, data2, "kafka-controller", "127.0.0.1:9406"))["kafka_region"]; got != "us-east" {
		t.Fatalf("regional controller kafka_region = %q, want us-east", got)
	}
	findScrapeTarget(t, data2, "kafka-broker", "127.0.0.1:9405")
	findScrapeTarget(t, data2, "redis-foghorn", "127.0.0.1:16379")

	core := buildVMAgentScrapeTargets(manifest, "core-1")
	assertUniqueScrapeJobNames(t, core)
	findScrapeTarget(t, core, "node-exporter", "127.0.0.1:9110")
	findScrapeTarget(t, core, "redis-chatwoot", "127.0.0.1:16380")
	pg := findScrapeTarget(t, core, "postgres-exporter-support", "127.0.0.1:15432")
	if got := scrapeTargetLabels(t, pg)["frameworks_service"]; got != "postgres" {
		t.Fatalf("postgres frameworks_service = %q, want postgres", got)
	}
	for _, target := range core {
		if strings.HasPrefix(target["job_name"].(string), "kafka-") {
			t.Fatalf("core-1 runs no Kafka but got %#v", target)
		}
	}
}

func TestBuildVMAgentScrapeTargetsIncludesClickHouse(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"clickhouse-1": {ExternalIP: "10.0.0.10"},
		},
		Infrastructure: inventory.InfrastructureConfig{
			ClickHouse: &inventory.ClickHouseConfig{
				Enabled: true,
				Nodes:   []inventory.ClickHouseNode{{Host: "clickhouse-1", ID: 1}},
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "clickhouse-1")
	target := findScrapeTarget(t, targets, "clickhouse", "127.0.0.1:9363")
	labels := scrapeTargetLabels(t, target)
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
	if got := labels["frameworks_source"]; got != "infrastructure" {
		t.Fatalf("frameworks_source = %q, want infrastructure", got)
	}
}

func TestBuildVMAgentScrapeTargetsIncludesMistServer(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"mistserver": {
				Enabled: true,
				Host:    "edge-1",
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "edge-1")
	target := findScrapeTarget(t, targets, "mistserver", "127.0.0.1:8080")
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
	if got := scrapeTargetLabels(t, target)["frameworks_service"]; got != "mistserver" {
		t.Fatalf("frameworks_service = %q, want mistserver", got)
	}
}

func TestBuildVMAgentScrapeTargetsUsesDecklogMetricsPort(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"decklog": {
				Enabled: true,
				Host:    "regional-eu-1",
				Port:    18006,
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "regional-eu-1")
	target := findScrapeTarget(t, targets, "decklog", "127.0.0.1:18026")
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
}

func TestBuildVMAgentScrapeTargetsUsesLivepeerGatewayCLIAddr(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10"},
		},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true,
				Host:    "regional-eu-1",
				Port:    8935,
				Config: map[string]string{
					"cli_addr": ":7935",
				},
			},
		},
	}

	targets := buildVMAgentScrapeTargets(manifest, "regional-eu-1")
	target := findScrapeTarget(t, targets, "livepeer-gateway", "127.0.0.1:7935")
	if got := target["path"]; got != "/metrics" {
		t.Fatalf("path = %v, want /metrics", got)
	}
}

func TestBuildServiceEnvVarsVMAgentPrefersVMAUTHWriteURL(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-1":  {ExternalIP: "10.0.0.10"},
			"regional-1": {ExternalIP: "10.0.0.11"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {
				Enabled: true,
				Host:    "central-1",
				Port:    8428,
				Config: map[string]string{
					"VM_HTTP_AUTH_USERNAME": "telemetry",
					"VM_HTTP_AUTH_PASSWORD": "secret",
				},
			},
			"vmauth": {
				Enabled: true,
				Host:    "central-1",
				Port:    8427,
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Type:      "vmagent",
		ServiceID: "vmagent",
		Host:      "regional-1",
	}, manifest, map[string]any{}, "", "", nil, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars vmagent: %v", err)
	}
	if got := env["VMAGENT_REMOTE_WRITE_URL"]; got != "http://vmauth.internal:8427/api/v1/write" {
		t.Fatalf("VMAGENT_REMOTE_WRITE_URL = %q, want vmauth write URL", got)
	}
	if got := env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME"]; got != "telemetry" {
		t.Fatalf("VMAGENT_REMOTE_WRITE_BASIC_AUTH_USERNAME = %q, want telemetry", got)
	}
	if got := env["VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD"]; got != "secret" {
		t.Fatalf("VMAGENT_REMOTE_WRITE_BASIC_AUTH_PASSWORD = %q, want secret", got)
	}
}

func TestBuildServiceEnvVarsVMAgentFallsBackToVictoriaMetricsAlias(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-1":  {ExternalIP: "10.0.0.10"},
			"regional-1": {ExternalIP: "10.0.0.11"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {
				Enabled: true,
				Host:    "central-1",
				Port:    8428,
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Type:      "vmagent",
		ServiceID: "vmagent",
		Host:      "regional-1",
	}, manifest, map[string]any{}, "", "", nil, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars vmagent: %v", err)
	}
	if got := env["VMAGENT_REMOTE_WRITE_URL"]; got != "http://victoriametrics.internal:8428/api/v1/write" {
		t.Fatalf("VMAGENT_REMOTE_WRITE_URL = %q, want victoriametrics alias write URL", got)
	}
}

func TestBuildServiceEnvVarsVMAUTHUpstreamUsesVictoriaMetricsAlias(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"central-1": {ExternalIP: "10.0.0.10"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {
				Enabled: true,
				Host:    "central-1",
				Port:    8428,
			},
		},
	}

	env, err := buildServiceEnvVars(&orchestrator.Task{
		Type:      "vmauth",
		ServiceID: "vmauth",
		Host:      "central-1",
	}, manifest, map[string]any{}, "", "", nil, nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars vmauth: %v", err)
	}
	if got := env["VMAUTH_UPSTREAM_WRITE_URL"]; got != "http://victoriametrics.internal:8428/api/v1/write" {
		t.Fatalf("VMAUTH_UPSTREAM_WRITE_URL = %q, want victoriametrics alias write URL", got)
	}
}

func TestEnsureEdgeTelemetryJWTKeypairRequiresDurablePrivateKey(t *testing.T) {
	err := ensureEdgeTelemetryJWTKeypair(map[string]any{}, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64 is required") {
		t.Fatalf("ensureEdgeTelemetryJWTKeypair error = %v, want durable private key requirement", err)
	}
}

func TestEnsureEdgeTelemetryJWTKeypairDerivesPublicKey(t *testing.T) {
	env := map[string]string{
		"EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64": testEdgeTelemetryPrivateKeyB64(t),
	}
	runtimeData := map[string]any{}
	if err := ensureEdgeTelemetryJWTKeypair(runtimeData, env); err != nil {
		t.Fatalf("ensureEdgeTelemetryJWTKeypair: %v", err)
	}
	if _, ok := env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"]; ok {
		t.Fatal("derived public key must not mutate shared env")
	}
	if got, _ := runtimeData["edge_telemetry_jwt_public_key_pem_b64"].(string); strings.TrimSpace(got) == "" {
		t.Fatal("runtime public key should be derived")
	}
}

func TestBuildServiceEnvVarsScopesDerivedTelemetryPublicKey(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Services: map[string]inventory.ServiceConfig{
			"bridge":  {Enabled: true},
			"foghorn": {Enabled: true},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true},
		},
	}
	sharedEnv := map[string]string{
		"EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64": testEdgeTelemetryPrivateKeyB64(t),
	}
	runtimeData := map[string]any{}
	if err := ensureEdgeTelemetryJWTKeypair(runtimeData, sharedEnv); err != nil {
		t.Fatalf("ensureEdgeTelemetryJWTKeypair: %v", err)
	}

	bridgeEnv, err := buildServiceEnvVars(&orchestrator.Task{
		Type: "bridge", ServiceID: "bridge",
	}, manifest, runtimeData, "", "", sharedEnv, nil, "native")
	if err != nil {
		t.Fatalf("build bridge env: %v", err)
	}
	if _, ok := bridgeEnv["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"]; ok {
		t.Fatal("unrelated service inherited derived telemetry public key")
	}

	foghornEnv, err := buildServiceEnvVars(&orchestrator.Task{
		Type: "foghorn", ServiceID: "foghorn",
	}, manifest, runtimeData, "", "", sharedEnv, nil, "native")
	if err != nil {
		t.Fatalf("build foghorn env: %v", err)
	}
	if strings.TrimSpace(foghornEnv["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"]) == "" {
		t.Fatal("foghorn did not receive derived telemetry public key")
	}
}

func TestValidateEdgeTelemetryTopologyRequiresReverseProxyOnVMAUTHHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"control-1": {ExternalIP: "10.0.0.10"},
			"router-1":  {ExternalIP: "10.0.0.11"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {Type: "edge", Roles: []string{"media"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "control-1"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"caddy": {Enabled: true, Host: "router-1"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "control-1"},
		},
	}
	err := validateEdgeTelemetryTopology(manifest, map[string]string{
		"EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64": testEdgeTelemetryPrivateKeyB64(t),
	})
	if err == nil || !strings.Contains(err.Error(), "on every vmauth host") {
		t.Fatalf("validateEdgeTelemetryTopology error = %v, want missing reverse proxy failure", err)
	}
}

func TestValidateEdgeTelemetryTopologyAcceptsDurableKeyAndCaddyPlacement(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"control-1": {ExternalIP: "10.0.0.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {Type: "edge", Roles: []string{"media"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "control-1"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"caddy": {Enabled: true, Host: "control-1"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "control-1"},
		},
	}
	env := map[string]string{
		"EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64": testEdgeTelemetryPrivateKeyB64(t),
	}
	if err := validateEdgeTelemetryTopology(manifest, env); err != nil {
		t.Fatalf("validateEdgeTelemetryTopology: %v", err)
	}
	if _, ok := env["EDGE_TELEMETRY_JWT_PUBLIC_KEY_PEM_B64"]; ok {
		t.Fatal("topology validation must not add derived material to shared env")
	}
}

func TestValidateEdgeTelemetryTopologyAcceptsNginxSupersetPlacement(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"central-1":  {ExternalIP: "10.0.0.9"},
			"regional-1": {ExternalIP: "10.0.0.10"},
			"regional-2": {ExternalIP: "10.0.0.11"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {Type: "edge", Roles: []string{"media"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn": {Enabled: true, Host: "regional-1"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Hosts: []string{"central-1", "regional-1", "regional-2"}},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Hosts: []string{"regional-1", "regional-2"}},
		},
	}
	env := map[string]string{
		"EDGE_TELEMETRY_JWT_PRIVATE_KEY_PEM_B64": testEdgeTelemetryPrivateKeyB64(t),
	}
	if err := validateEdgeTelemetryTopology(manifest, env); err != nil {
		t.Fatalf("validateEdgeTelemetryTopology: %v", err)
	}
}

func findScrapeTarget(t *testing.T, targets []map[string]any, jobName, address string) map[string]any {
	t.Helper()
	for _, target := range targets {
		if target["job_name"] != jobName {
			continue
		}
		addresses, ok := target["targets"].([]string)
		if !ok {
			t.Fatalf("target %s has invalid targets: %#v", jobName, target["targets"])
		}
		if slices.Contains(addresses, address) {
			return target
		}
	}
	t.Fatalf("scrape target %s/%s not found in %#v", jobName, address, targets)
	return nil
}

func scrapeTargetLabels(t *testing.T, target map[string]any) map[string]string {
	t.Helper()
	labels, ok := target["labels"].(map[string]string)
	if !ok {
		t.Fatalf("target has invalid labels: %#v", target["labels"])
	}
	return labels
}

func assertUniqueScrapeJobNames(t *testing.T, targets []map[string]any) {
	t.Helper()
	seen := map[string]struct{}{}
	for _, target := range targets {
		jobName, ok := target["job_name"].(string)
		if !ok || jobName == "" {
			t.Fatalf("target has invalid job_name: %#v", target["job_name"])
		}
		if _, exists := seen[jobName]; exists {
			t.Fatalf("duplicate scrape job_name %q in %#v", jobName, targets)
		}
		seen[jobName] = struct{}{}
	}
}

func TestBuildTaskConfigBuildsProxySitesForReverseProxy(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {},
		},
		Services: map[string]inventory.ServiceConfig{
			"chartroom": {Enabled: true, Host: "edge-1", Port: 18030},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"caddy": {Enabled: true, Host: "edge-1", Mode: "native"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "caddy",
		Type:      "caddy",
		ServiceID: "caddy",
		Host:      "edge-1",
		ClusterID: "media-a",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("sites missing or wrong type: %#v", cfg.Metadata["sites"])
	}
	if got := sites[0]["upstream"]; got != "127.0.0.1:18030" {
		t.Fatalf("upstream = %v", got)
	}
	domains, ok := sites[0]["domains"].([]string)
	if !ok || len(domains) == 0 {
		t.Fatalf("domains missing or wrong type: %#v", sites[0]["domains"])
	}
}

func TestBuildTaskConfigAllowsNativeNginxProxySites(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {},
		},
		Services: map[string]inventory.ServiceConfig{
			"bridge": {Enabled: true, Host: "edge-1", Port: 18000},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "edge-1", Mode: "native"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "edge-1",
		ClusterID: "media-a",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	if cfg.Mode != "native" {
		t.Fatalf("mode = %q, want native", cfg.Mode)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}
	if got := sites[0]["upstream"]; got != "127.0.0.1:18000" {
		t.Fatalf("upstream = %v", got)
	}
}

// Bridge in either mode, and every Compose-deployed service, listen only on
// loopback and the WireGuard address, so their proxy sites are marked for the
// role to route a docker-mode proxy over WireGuard; a native service on every
// interface is not marked.
func TestBuildTaskConfigMarksBridgeProxySitesMeshOnly(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a", WireguardIP: "10.88.0.10"},
		},
		Clusters: map[string]inventory.ClusterConfig{"media-a": {}},
		Services: map[string]inventory.ServiceConfig{
			"bridge":    {Enabled: true, Host: "edge-1", Port: 18000, Mode: "native"},
			"chartroom": {Enabled: true, Host: "edge-1", Port: 18030, Mode: "native"},
			"foredeck":  {Enabled: true, Host: "edge-1", Port: 18031},
			"logbook":   {Enabled: true, Host: "edge-1", Port: 18033, Mode: "docker"},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "edge-1", Mode: "docker"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name: "nginx", Type: "nginx", ServiceID: "nginx", Host: "edge-1", ClusterID: "media-a", Phase: orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("proxy_sites missing: %#v", cfg.Metadata["proxy_sites"])
	}
	marked := map[string]bool{}
	for _, site := range sites {
		name, _ := site["name"].(string)
		meshOnly, _ := site["mesh_only"].(bool)
		for _, service := range []string{"bridge", "chartroom", "foredeck", "logbook"} {
			if strings.HasPrefix(name, service) {
				marked[service] = meshOnly
			}
		}
	}
	want := map[string]bool{"bridge": true, "chartroom": false, "foredeck": true, "logbook": true}
	if !reflect.DeepEqual(marked, want) {
		t.Fatalf("mesh_only by service = %v, want %v (sites %#v)", marked, want, sites)
	}
}

// A docker-mode nginx fronting Foghorn reaches it for tenant-alias playback on
// the WireGuard address: Foghorn listens there and on loopback in both modes,
// never on the Docker gateway.
func TestBuildTaskConfigMarksTenantAliasPlaybackMeshOnlyForComposeFoghorn(t *testing.T) {
	for _, mode := range []string{"docker", "native"} {
		manifest := &inventory.Manifest{
			Profile:    "dev",
			RootDomain: "frameworks.network",
			Hosts: map[string]inventory.Host{
				"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a", WireguardIP: "10.88.0.10"},
			},
			Clusters: map[string]inventory.ClusterConfig{"media-a": {}},
			Services: map[string]inventory.ServiceConfig{
				"foghorn": {Enabled: true, Host: "edge-1", Port: 18008, Mode: mode},
			},
			Interfaces: map[string]inventory.ServiceConfig{
				"nginx": {Enabled: true, Host: "edge-1", Mode: "docker"},
			},
		}
		cfg, err := buildTaskConfig(&orchestrator.Task{
			Name: "nginx", Type: "nginx", ServiceID: "nginx", Host: "edge-1", ClusterID: "media-a", Phase: orchestrator.PhaseInterfaces,
		}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
		if err != nil {
			t.Fatalf("buildTaskConfig: %v", err)
		}
		tap, ok := cfg.Metadata["tenant_alias_playback"].(map[string]any)
		if !ok {
			t.Fatalf("%s: tenant_alias_playback missing: %#v", mode, cfg.Metadata)
		}
		if got, _ := tap["mesh_only"].(bool); !got {
			t.Fatalf("%s foghorn: tenant_alias_playback mesh_only = %v", mode, got)
		}
	}
}

func TestBuildTaskConfigBridgeProxySitesCarryCellPeerReplicasAsBackups(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "staging",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"eu-1":         {ExternalIP: "192.0.2.1", Cluster: "regional-eu", WireguardIP: "10.89.0.1"},
			"eu-2":         {ExternalIP: "192.0.2.2", Cluster: "regional-eu", WireguardIP: "10.89.0.2"},
			"eu-3":         {ExternalIP: "192.0.2.3", Cluster: "regional-eu", WireguardIP: "10.89.0.3"},
			"eu-no-mesh":   {ExternalIP: "192.0.2.4", Cluster: "regional-eu"},
			"us-1":         {ExternalIP: "192.0.2.5", Cluster: "regional-us", WireguardIP: "10.89.1.1"},
			"eu-no-bridge": {ExternalIP: "192.0.2.6", Cluster: "regional-eu", WireguardIP: "10.89.0.6"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"regional-eu": {Type: "central"},
			"regional-us": {Type: "central"},
		},
		Services: map[string]inventory.ServiceConfig{
			"bridge":    {Enabled: true, Hosts: []string{"eu-1", "eu-2", "eu-3", "eu-no-mesh", "us-1"}, Port: 18000},
			"chartroom": {Enabled: true, Hosts: []string{"eu-1", "eu-2"}, Port: 18030},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Hosts: []string{"eu-1", "eu-2", "eu-3", "us-1"}, Mode: "native"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "eu-2",
		ClusterID: "regional-eu",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}
	var bridgeSites, chartroomSites int
	for _, site := range sites {
		switch site["name"] {
		case "bridge":
			bridgeSites++
			if got := site["upstream"]; got != "127.0.0.1:18000" {
				t.Fatalf("bridge upstream = %v, want the local replica", got)
			}
			// Same-cell peers by mesh address only: not itself, not the other
			// region's replica, not a peer without a mesh address.
			want := []string{"10.89.0.1:18000", "10.89.0.3:18000"}
			if got := stringSliceFromAny(site["backup_upstreams"]); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("bridge backup_upstreams = %v, want %v", got, want)
			}
		case "chartroom":
			chartroomSites++
			if _, ok := site["backup_upstreams"]; ok {
				t.Fatalf("chartroom is not a failover service but got backups: %#v", site)
			}
		}
	}
	if bridgeSites == 0 || chartroomSites == 0 {
		t.Fatalf("expected bridge and chartroom sites, got %#v", sites)
	}
}

func TestBuildTaskConfigProxySitesResolveDeployAliases(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10", Cluster: "regional-eu-primary"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"regional-eu-primary": {Type: "central"},
			"media-eu-1":          {Name: "media-eu-1", Type: "edge", PlatformOfficial: true},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-eu":  {Enabled: true, Deploy: "foghorn", Host: "regional-eu-1", Cluster: "media-eu-1", Port: 18008},
			"chandler-eu": {Enabled: true, Deploy: "chandler", Host: "regional-eu-1", Cluster: "media-eu-1", Port: 18020},
			"livepeer-eu": {Enabled: true, Deploy: "livepeer-gateway", Host: "regional-eu-1", Cluster: "media-eu-1", Port: 8935},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "regional-eu-1", Mode: "native"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "regional-eu-1",
		ClusterID: "regional-eu-primary",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) == 0 {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}

	byDomain := map[string]map[string]any{}
	for _, site := range sites {
		for _, domain := range stringSliceFromAny(site["domains"]) {
			byDomain[domain] = site
		}
	}
	for _, domain := range []string{
		"foghorn.media-eu-1.frameworks.network",
		"foghorn.frameworks.network",
		"chandler.media-eu-1.frameworks.network",
		"chandler.frameworks.network",
		"livepeer.media-eu-1.frameworks.network",
		"livepeer.frameworks.network",
	} {
		if _, ok := byDomain[domain]; !ok {
			t.Fatalf("missing alias-derived proxy site for %s; got %#v", domain, sites)
		}
	}
	if got := byDomain["foghorn.frameworks.network"]["upstream"]; got != "127.0.0.1:18008" {
		t.Fatalf("global foghorn upstream = %v, want 127.0.0.1:18008", got)
	}
	if got := byDomain["livepeer.frameworks.network"]["upstream"]; got != "127.0.0.1:8935" {
		t.Fatalf("global livepeer upstream = %v, want 127.0.0.1:8935", got)
	}
	if got := byDomain["foghorn.frameworks.network"]["tls_bundle_id"]; got != "wildcard-frameworks-network" {
		t.Fatalf("global foghorn tls_bundle_id = %v, want wildcard-frameworks-network", got)
	}
	if _, ok := byDomain["foghorn.regional-eu-primary.frameworks.network"]; ok {
		t.Fatalf("foghorn alias should not use physical host cluster domain; got %#v", sites)
	}
	if got := byDomain["livepeer.media-eu-1.frameworks.network"]["profile"]; got != "media_ingest" {
		t.Fatalf("livepeer alias profile = %v, want media_ingest", got)
	}
}

func TestBuildTaskConfigManagedBundleIDHasCanonicalTLSPaths(t *testing.T) {
	// Privateer-managed bundles must use the canonical on-disk paths under
	// ingress.TLSRoot regardless of any tls_cert_path / tls_key_path /
	// tls_mode in TLSBundle or IngressSite metadata. Letting metadata win
	// would let nginx be aimed at a different file than the one Privateer
	// rotates.
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "edge-1", Mode: "native"},
		},
		TLSBundles: map[string]inventory.TLSBundleConfig{
			"bridge-cert": {Metadata: map[string]string{
				// These should be ignored — the site is bundle-managed.
				"tls_cert_path": "/operator/legacy/bridge.crt",
				"tls_key_path":  "/operator/legacy/bridge.key",
				"tls_mode":      "internal",
			}},
		},
		IngressSites: map[string]inventory.IngressSiteConfig{
			"bridge-graphql": {
				Node:        "edge-1",
				Domains:     []string{"bridge.frameworks.network"},
				TLSBundleID: "bridge-cert",
				Kind:        "reverse_proxy_http",
				Upstream:    "127.0.0.1:18000",
				Metadata: map[string]string{
					// path_prefix is non-TLS metadata and remains overridable.
					"path_prefix": "/graphql",
					// Re-asserted at the IngressSite level too: still ignored.
					"tls_cert_path": "/site/level/bridge.crt",
				},
			},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "edge-1",
		ClusterID: "media-a",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) != 1 {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}
	site := sites[0]
	if got := site["tls_cert_path"]; got != "/etc/frameworks/ingress/tls/bridge-cert/tls.crt" {
		t.Fatalf("tls_cert_path = %v; managed bundles must use canonical path", got)
	}
	if got := site["tls_key_path"]; got != "/etc/frameworks/ingress/tls/bridge-cert/tls.key" {
		t.Fatalf("tls_key_path = %v; managed bundles must use canonical path", got)
	}
	if got := site["tls_mode"]; got != "files" {
		t.Fatalf("tls_mode = %v; managed bundles must be files", got)
	}
	if got := site["path_prefix"]; got != "/graphql" {
		t.Fatalf("path_prefix = %v; non-TLS metadata is still overridable", got)
	}
}

func TestBuildTaskConfigUnmanagedSiteRetainsManualTLSPaths(t *testing.T) {
	// A site without tls_bundle_id is operator-managed end-to-end: paths
	// from metadata still flow through unchanged so existing manual-TLS
	// deployments keep working.
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "edge-1", Mode: "native"},
		},
		IngressSites: map[string]inventory.IngressSiteConfig{
			"manual": {
				Node:     "edge-1",
				Domains:  []string{"legacy.frameworks.network"},
				Kind:     "reverse_proxy_http",
				Upstream: "127.0.0.1:18099",
				Metadata: map[string]string{
					"tls_mode":      "files",
					"tls_cert_path": "/operator/legacy/legacy.crt",
					"tls_key_path":  "/operator/legacy/legacy.key",
				},
			},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "edge-1",
		ClusterID: "media-a",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok || len(sites) != 1 {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}
	site := sites[0]
	if got := site["tls_cert_path"]; got != "/operator/legacy/legacy.crt" {
		t.Fatalf("tls_cert_path = %v; manual TLS paths must flow through for non-managed sites", got)
	}
	if got := site["tls_key_path"]; got != "/operator/legacy/legacy.key" {
		t.Fatalf("tls_key_path = %v", got)
	}
	if got := site["tls_mode"]; got != "files" {
		t.Fatalf("tls_mode = %v", got)
	}
}

func TestBuildTaskConfigDedupesProxySites(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"edge-1": {ExternalIP: "10.0.0.10", Cluster: "media-a"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {Name: "Media A"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Host: "edge-1", Port: 8427},
		},
		Interfaces: map[string]inventory.ServiceConfig{
			"nginx": {Enabled: true, Host: "edge-1", Mode: "native"},
		},
	}
	cfg, err := buildTaskConfig(&orchestrator.Task{
		Name:      "nginx",
		Type:      "nginx",
		ServiceID: "nginx",
		Host:      "edge-1",
		ClusterID: "media-a",
		Phase:     orchestrator.PhaseInterfaces,
	}, manifest, map[string]any{}, false, "", map[string]string{}, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig returned error: %v", err)
	}
	sites, ok := cfg.Metadata["proxy_sites"].([]map[string]any)
	if !ok {
		t.Fatalf("proxy_sites missing or wrong type: %#v", cfg.Metadata["proxy_sites"])
	}
	if len(sites) != 1 {
		t.Fatalf("proxy_sites len = %d, want 1: %#v", len(sites), sites)
	}
}

func TestBuildExtraProxyRoutesForHostScopesVMAUTHByRegion(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": {ExternalIP: "10.0.0.10", Cluster: "regional-eu"},
			"regional-us-1": {ExternalIP: "10.0.0.11", Cluster: "regional-us"},
		},
		Clusters: map[string]inventory.ClusterConfig{
			"regional-eu": {Name: "Regional EU", Type: "regional", Region: "eu-west"},
			"regional-us": {Name: "Regional US", Type: "regional", Region: "us-east"},
			"media-eu-1":  {Name: "Media EU 1", Type: "edge", Default: true, Roles: []string{"media"}, Region: "eu-west"},
			"media-us-1":  {Name: "Media US 1", Type: "edge", Roles: []string{"media"}, Region: "us-east"},
		},
		Observability: map[string]inventory.ServiceConfig{
			"vmauth": {Enabled: true, Hosts: []string{"regional-eu-1", "regional-us-1"}, Port: 8427},
		},
	}

	routes := buildExtraProxyRoutesForHost(manifest, "regional-eu-1", "regional-eu")
	if len(routes) != 1 {
		t.Fatalf("routes len = %d, want 1: %#v", len(routes), routes)
	}
	domains := map[string]bool{}
	for _, route := range routes {
		names, ok := route["server_names"].([]string)
		if !ok || len(names) != 1 {
			t.Fatalf("route server_names = %#v", route["server_names"])
		}
		domains[names[0]] = true
	}
	if !domains["telemetry.media-eu-1.frameworks.network"] {
		t.Fatalf("missing EU route; got %#v", domains)
	}
	if domains["telemetry.media-us-1.frameworks.network"] {
		t.Fatalf("EU host must not publish US telemetry route; got %#v", domains)
	}
}

func TestValidateGatewayMeshCoverageRejectsGatewayOutsidePrivateerHosts(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.10", Roles: []string{"control"}},
			"core-2": {ExternalIP: "10.0.0.11", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer": {
				Enabled: true,
				Host:    "core-1",
			},
			"livepeer-gateway": {
				Enabled: true,
				Host:    "core-2",
			},
		},
	}

	err := validateGatewayMeshCoverage(manifest)
	if err == nil {
		t.Fatal("expected mesh coverage validation error")
	}
	if !strings.Contains(err.Error(), "core-2") {
		t.Fatalf("expected gateway host in error, got %v", err)
	}
}

func TestValidateGatewayMeshCoverageAllowsGatewayOnPrivateerHost(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.10", Roles: []string{"control"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer": {
				Enabled: true,
			},
			"livepeer-gateway": {
				Enabled: true,
				Host:    "core-1",
			},
		},
	}

	if err := validateGatewayMeshCoverage(manifest); err != nil {
		t.Fatalf("expected mesh coverage validation to pass, got %v", err)
	}
}

func TestPhaseRequiresGatewayMeshValidation(t *testing.T) {
	tests := []struct {
		name  string
		phase orchestrator.Phase
		want  bool
	}{
		{name: "infrastructure", phase: orchestrator.PhaseInfrastructure, want: false},
		{name: "applications", phase: orchestrator.PhaseApplications, want: true},
		{name: "interfaces", phase: orchestrator.PhaseInterfaces, want: false},
		{name: "all", phase: orchestrator.PhaseAll, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := phaseRequiresGatewayMeshValidation(tt.phase); got != tt.want {
				t.Fatalf("phaseRequiresGatewayMeshValidation(%v) = %v, want %v", tt.phase, got, tt.want)
			}
		})
	}
}

func TestQuartermasterMeshGRPCAddrUsesMeshIP(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "core-1", GRPCPort: 19002},
		},
	}
	got := quartermasterMeshGRPCAddr(manifest)
	if got != "10.88.0.2:19002" {
		t.Fatalf("quartermasterMeshGRPCAddr = %q, want 10.88.0.2:19002", got)
	}
}

func TestQuartermasterMeshGRPCAddrDefaultPort(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "core-1"},
		},
	}
	got := quartermasterMeshGRPCAddr(manifest)
	if got != "10.88.0.2:19002" {
		t.Fatalf("quartermasterMeshGRPCAddr = %q, want 10.88.0.2:19002", got)
	}
}

func TestQuartermasterMeshGRPCAddrListsEveryReplica(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
			"core-2": {ExternalIP: "203.0.113.6", WireguardIP: "10.88.0.3"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Hosts: []string{"core-1", "core-2"}},
		},
	}
	if got := quartermasterMeshGRPCAddr(manifest); got != "10.88.0.2:19002,10.88.0.3:19002" {
		t.Fatalf("quartermasterMeshGRPCAddr = %q, want both replicas", got)
	}
}

func TestBuildTaskConfigGivesPrivateerEveryQuartermasterAddress(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"core-1": {Name: "core-1", ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
			"core-2": {Name: "core-2", ExternalIP: "203.0.113.6", WireguardIP: "10.88.0.3"},
			"edge-1": {Name: "edge-1", ExternalIP: "203.0.113.7", WireguardIP: "10.88.0.4"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Hosts: []string{"core-1", "core-2"}},
			"privateer":     {Enabled: true},
		},
	}
	task := orchestrator.NewServiceTask("privateer", "privateer", "edge-1", "edge-1", orchestrator.PhaseMesh)
	cfg, err := buildTaskConfig(task, manifest, map[string]any{}, false, "", nil, nil, nil)
	if err != nil {
		t.Fatalf("buildTaskConfig(privateer): %v", err)
	}
	if got := cfg.EnvVars["QUARTERMASTER_GRPC_ADDR"]; got != "10.88.0.2:19002,10.88.0.3:19002" {
		t.Fatalf("QUARTERMASTER_GRPC_ADDR = %q, want every Quartermaster replica", got)
	}
}

func TestQuartermasterMeshGRPCAddrMissingService(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"}},
	}
	if got := quartermasterMeshGRPCAddr(manifest); got != "" {
		t.Fatalf("quartermasterMeshGRPCAddr = %q, want empty", got)
	}
}

func TestPrivateerStaticPeersIncludeQuartermasterAcrossClusters(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"core":     {},
			"regional": {},
		},
		Hosts: map[string]inventory.Host{
			"central-1": {
				Cluster:            "core",
				ExternalIP:         "203.0.113.10",
				WireguardIP:        "10.88.0.10",
				WireguardPublicKey: "central-pub",
			},
			"regional-1": {
				Cluster:            "regional",
				ExternalIP:         "203.0.113.20",
				WireguardIP:        "10.88.1.20",
				WireguardPublicKey: "regional-1-pub",
			},
			"regional-2": {
				Cluster:            "regional",
				ExternalIP:         "203.0.113.21",
				WireguardIP:        "10.88.1.21",
				WireguardPublicKey: "regional-2-pub",
			},
			"us-1": {
				Cluster:            "us",
				ExternalIP:         "203.0.113.30",
				WireguardIP:        "10.88.2.30",
				WireguardPublicKey: "us-pub",
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "central-1"},
			"privateer":     {Enabled: true},
		},
	}

	peers := buildPrivateerStaticPeers(manifest, "regional-1")
	got := map[string][]string{}
	for _, peer := range peers {
		name, _ := peer["name"].(string)
		allowed, _ := peer["allowed_ips"].([]string)
		got[name] = allowed
	}

	if _, ok := got["central-1"]; !ok {
		t.Fatalf("expected quartermaster host central-1 in privateer seed peers, got %#v", peers)
	}
	if got["central-1"][0] != "10.88.0.10/32" {
		t.Fatalf("central-1 allowed IPs = %v, want 10.88.0.10/32", got["central-1"])
	}
	if _, ok := got["regional-2"]; !ok {
		t.Fatalf("expected same-cluster peer regional-2, got %#v", peers)
	}
	if _, ok := got["us-1"]; ok {
		t.Fatalf("unexpected unrelated cross-cluster privateer peer us-1, got %#v", peers)
	}
}

func TestPrivateerStaticPeersIncludeReciprocalDependencyConsumers(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"core":  {},
			"media": {},
		},
		Hosts: map[string]inventory.Host{
			"central-1": {
				Cluster:            "core",
				ExternalIP:         "203.0.113.10",
				WireguardIP:        "10.88.0.10",
				WireguardPublicKey: "central-pub",
			},
			"media-1": {
				Cluster:            "media",
				ExternalIP:         "203.0.113.20",
				WireguardIP:        "10.88.1.20",
				WireguardPublicKey: "media-pub",
			},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "central-1"},
			"chandler-us":   {Enabled: true, Deploy: "chandler", Cluster: "media", Host: "media-1"},
			"privateer":     {Enabled: true},
		},
	}

	peers := buildPrivateerStaticPeers(manifest, "central-1")
	got := map[string]struct{}{}
	for _, peer := range peers {
		name, _ := peer["name"].(string)
		got[name] = struct{}{}
	}

	if _, ok := got["media-1"]; !ok {
		t.Fatalf("expected provider central-1 to include reciprocal chandler consumer media-1, got %#v", peers)
	}
}

func TestPlannedProvisionHostsDedupesAndSorts(t *testing.T) {
	plan := &orchestrator.ExecutionPlan{
		AllTasks: []*orchestrator.Task{
			{Host: "regional-2"},
			{Host: "central-1"},
			{Host: "regional-2"},
			{Host: ""},
			nil,
		},
	}
	got := plannedProvisionHosts(plan)
	want := []string{"central-1", "regional-2"}
	if !slices.Equal(got, want) {
		t.Fatalf("plannedProvisionHosts = %v, want %v", got, want)
	}
}

func TestPrivateerSeedDNSUsesTopologyScopedAliases(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"core":     {},
			"regional": {Region: "eu-west"},
			"media-eu": {},
			"us":       {Region: "us-east"},
		},
		Hosts: map[string]inventory.Host{
			"central-1":  {Cluster: "core", WireguardIP: "10.88.0.10"},
			"central-2":  {Cluster: "core", WireguardIP: "10.88.0.11"},
			"regional-1": {Cluster: "regional", WireguardIP: "10.88.1.20"},
			"us-1":       {Cluster: "us", WireguardIP: "10.88.2.20"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "central-1"},
			"purser":        {Enabled: true, Host: "central-2"},
			"decklog-eu":    {Enabled: true, Deploy: "decklog", Host: "regional-1"},
			"decklog-us":    {Enabled: true, Deploy: "decklog", Host: "us-1"},
			"signalman":     {Enabled: true, Hosts: []string{"regional-1", "us-1"}},
			"bridge":        {Enabled: true, Host: "regional-1"},
			"chandler-eu":   {Enabled: true, Deploy: "chandler", Cluster: "media-eu", Host: "regional-1"},
			"foghorn-eu":    {Enabled: true, Deploy: "foghorn", Cluster: "media-eu", Host: "regional-1"},
		},
	}

	dns := buildPrivateerSeedDNS(manifest, "regional-1")
	if got := dns["quartermaster"]; len(got) != 1 || got[0] != "10.88.0.10" {
		t.Fatalf("quartermaster DNS = %v, want [10.88.0.10]", got)
	}
	if got := dns["purser"]; len(got) != 1 || got[0] != "10.88.0.11" {
		t.Fatalf("purser DNS = %v, want [10.88.0.11]", got)
	}
	if got := dns["decklog"]; len(got) != 1 || got[0] != "10.88.1.20" {
		t.Fatalf("decklog DNS = %v, want regional-local [10.88.1.20]", got)
	}
	if got := dns["chandler"]; len(got) != 1 || got[0] != "10.88.1.20" {
		t.Fatalf("chandler DNS = %v, want logical-cluster local [10.88.1.20]", got)
	}
	if got := dns["signalman"]; len(got) != 1 || got[0] != "10.88.1.20" {
		t.Fatalf("signalman DNS = %v, want regional-local [10.88.1.20]", got)
	}
	if got := dns["central-1"]; len(got) != 1 || got[0] != "10.88.0.10" {
		t.Fatalf("central-1 DNS = %v, want [10.88.0.10]", got)
	}
	if got := dns["central-2"]; len(got) != 1 || got[0] != "10.88.0.11" {
		t.Fatalf("central-2 DNS = %v, want [10.88.0.11]", got)
	}

	centralDNS := buildPrivateerSeedDNS(manifest, "central-1")
	if got, want := centralDNS["decklog"], []string{"10.88.1.20", "10.88.2.20"}; !slices.Equal(got, want) {
		t.Fatalf("central decklog DNS = %v, want global Decklog providers %v", got, want)
	}
}

// Control-plane replicas on hosts of two clusters are still one service to
// every caller: a Foghorn in a third cluster and a Bridge sharing a cluster
// with one replica both resolve and peer with every replica.
func TestPrivateerSeedDNSResolvesEveryControlPlaneReplicaAcrossClusters(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"core":     {Region: "eu-west"},
			"eu":       {Region: "eu-west"},
			"us":       {Region: "us-east"},
			"media-us": {Roles: []string{"media"}},
		},
		Hosts: map[string]inventory.Host{
			"central-1":  {Cluster: "core", WireguardIP: "10.88.0.10", WireguardPublicKey: "central-key"},
			"regional-1": {Cluster: "eu", WireguardIP: "10.88.1.20", WireguardPublicKey: "eu-key"},
			"us-1":       {Cluster: "us", WireguardIP: "10.88.2.20", WireguardPublicKey: "us-key"},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer":     {Enabled: true},
			"quartermaster": {Enabled: true, Hosts: []string{"central-1", "regional-1"}},
			"commodore":     {Enabled: true, Hosts: []string{"central-1", "regional-1"}},
			"purser":        {Enabled: true, Hosts: []string{"central-1", "regional-1"}},
			"bridge":        {Enabled: true, Hosts: []string{"regional-1", "us-1"}},
			"chandler-us":   {Enabled: true, Deploy: "chandler", Cluster: "media-us", Host: "us-1"},
			"foghorn-us":    {Enabled: true, Deploy: "foghorn", Cluster: "media-us", Host: "us-1"},
		},
	}
	both := []string{"10.88.0.10", "10.88.1.20"}
	for _, host := range []string{"us-1", "regional-1"} {
		dns := buildPrivateerSeedDNS(manifest, host)
		for _, alias := range []string{"quartermaster", "commodore", "purser"} {
			if got := dns[alias]; !slices.Equal(got, both) {
				t.Fatalf("%s: %s DNS = %v, want every replica %v", host, alias, got, both)
			}
		}
	}
	peers := privateerSeedPeerHosts(manifest, "us-1")
	for _, want := range []string{"central-1", "regional-1"} {
		if _, ok := peers[want]; !ok {
			t.Fatalf("us-1 privateer peers missing replica host %q in %v", want, sortedKeys(peers))
		}
	}
}

func TestPrivateerSeedDNSIncludesGlobalSkipperBridgeAlias(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"core": {},
			"eu":   {},
			"us":   {},
		},
		Hosts: map[string]inventory.Host{
			"central-1": {Cluster: "core", WireguardIP: "10.88.0.10", WireguardPublicKey: "central-key"},
			"bridge-eu": {Cluster: "eu", WireguardIP: "10.88.1.20", WireguardPublicKey: "eu-key"},
			"bridge-us": {Cluster: "us", WireguardIP: "10.88.2.20", WireguardPublicKey: "us-key"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "central-1"},
			"skipper":       {Enabled: true, Host: "central-1"},
			"bridge-eu":     {Enabled: true, Deploy: "bridge", Cluster: "eu", Host: "bridge-eu"},
			"bridge-us":     {Enabled: true, Deploy: "bridge", Cluster: "us", Host: "bridge-us"},
		},
	}

	dns := buildPrivateerSeedDNS(manifest, "central-1")
	if got, want := dns["bridge"], []string{"10.88.1.20", "10.88.2.20"}; !slices.Equal(got, want) {
		t.Fatalf("bridge DNS = %v, want %v", got, want)
	}

	peers := privateerSeedPeerHosts(manifest, "central-1")
	for _, want := range []string{"bridge-eu", "bridge-us"} {
		if _, ok := peers[want]; !ok {
			t.Fatalf("central privateer peers missing %q in %v", want, sortedKeys(peers))
		}
	}

	for _, bridgeHost := range []string{"bridge-eu", "bridge-us"} {
		reciprocal := privateerSeedPeerHosts(manifest, bridgeHost)
		if _, ok := reciprocal["central-1"]; !ok {
			t.Fatalf("%s privateer peers missing central-1 in %v", bridgeHost, sortedKeys(reciprocal))
		}
	}
}

func TestPrivateerSeedDNSIncludesMetricsAliasesForEffectiveVMAgentHost(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"central-1": {WireguardIP: "10.88.0.10", WireguardPublicKey: "central-key"},
			"yuga-1":    {WireguardIP: "10.88.0.20", WireguardPublicKey: "yuga-key"},
		},
		Services: map[string]inventory.ServiceConfig{
			"privateer": {Enabled: true, Hosts: []string{"central-1"}},
		},
		Observability: map[string]inventory.ServiceConfig{
			"victoriametrics": {Enabled: true, Host: "central-1"},
			"vmauth":          {Enabled: true, Host: "central-1"},
			"vmagent":         {Enabled: true, Hosts: []string{"central-1"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{
				Enabled: true,
				Engine:  "yugabyte",
				Nodes:   []inventory.PostgresNode{{Host: "yuga-1"}},
			},
		},
	}

	dns := buildPrivateerSeedDNS(manifest, "yuga-1")
	if got, want := dns["vmauth"], []string{"10.88.0.10"}; !slices.Equal(got, want) {
		t.Fatalf("vmauth DNS = %v, want %v", got, want)
	}
	if got, want := dns["victoriametrics"], []string{"10.88.0.10"}; !slices.Equal(got, want) {
		t.Fatalf("victoriametrics DNS = %v, want %v", got, want)
	}
}

// TestResolveServiceDialNoSessionPrefersMeshIP locks the no-session fallback:
// when a Session is not in play (doctor / status callers, off-mesh provisioning
// with --no-tunnel in the future), service-to-service addressing must still
// prefer the mesh address over the public ExternalIP. The session path is
// covered by remoteaccess.Session tests.
func TestResolveServiceDialNoSessionPrefersMeshIP(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
		},
		Services: map[string]inventory.ServiceConfig{
			"quartermaster": {Enabled: true, Host: "core-1", GRPCPort: 19002},
		},
	}
	addr, serverName, _, err := resolveServiceDial(context.Background(), manifest, nil, "quartermaster", 19002)
	if err != nil {
		t.Fatalf("resolveServiceDial returned error: %v", err)
	}
	if addr != "10.88.0.2:19002" {
		t.Fatalf("addr = %q, want mesh address", addr)
	}
	if serverName != "" {
		t.Fatalf("serverName = %q, want empty (no-session direct dial relies on dial-address default)", serverName)
	}
}

func TestResolveServiceDialNoSessionListsEveryReplica(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "203.0.113.5", WireguardIP: "10.88.0.2"},
			"core-2": {ExternalIP: "203.0.113.6"},
		},
		Services: map[string]inventory.ServiceConfig{
			"commodore": {Enabled: true, Hosts: []string{"core-1", "core-2"}},
		},
	}
	addr, _, _, err := resolveServiceDial(context.Background(), manifest, nil, "commodore", 19001)
	if err != nil {
		t.Fatalf("resolveServiceDial returned error: %v", err)
	}
	if addr != "10.88.0.2:19001,203.0.113.6:19001" {
		t.Fatalf("addr = %q, want every replica (mesh address, else external IP)", addr)
	}
	single, err := resolveServiceGRPCAddr(manifest, "commodore", 19001)
	if err != nil || single != "10.88.0.2:19001" {
		t.Fatalf("resolveServiceGRPCAddr = %q, %v; want the first replica", single, err)
	}
}

// TestInternalCAFromRuntimeReturnsBootstrapPEM pins the wiring that feeds the
// inline internal CA into every operator-originated gRPC client (Quartermaster,
// Purser, Commodore) during bootstrap. If this returns empty when the bundle
// is staged, non-dev profiles fall back to the system trust store and TLS
// verification fails before the trust store is distributed.
func TestInternalCAFromRuntimeReturnsBootstrapPEM(t *testing.T) {
	const samplePEM = "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n"
	got := internalCAFromRuntime(map[string]any{
		"internal_pki_bootstrap": &internalPKIBootstrap{CABundlePEM: samplePEM},
	})
	if got != samplePEM {
		t.Fatalf("internalCAFromRuntime = %q, want bootstrap PEM", got)
	}

	if internalCAFromRuntime(nil) != "" {
		t.Fatal("nil runtimeData should yield empty CA PEM")
	}
	if internalCAFromRuntime(map[string]any{}) != "" {
		t.Fatal("missing internal_pki_bootstrap key should yield empty CA PEM")
	}
	if internalCAFromRuntime(map[string]any{"internal_pki_bootstrap": (*internalPKIBootstrap)(nil)}) != "" {
		t.Fatal("nil bootstrap pointer should yield empty CA PEM")
	}
}

// TestBuildControlPlaneReportSurfacesQMResolutionFailureAsWarning pins
// the invariant: when Quartermaster cannot be resolved from the
// manifest, the report must carry Checked=true plus a warning, not the
// empty Checked=false that validateControlPlane's policy gate would
// read as success.
func TestBuildControlPlaneReportSurfacesQMResolutionFailureAsWarning(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		// No Services map → resolveServiceGRPCAddr fails for every name.
	}
	runtimeData := map[string]any{
		"system_tenant_id": "tenant-1",
		"service_token":    "secret",
	}

	report := buildControlPlaneReport(context.Background(), manifest, runtimeData, nil)

	if !report.Checked {
		t.Fatal("report.Checked must be true when resolution warnings exist; otherwise validateControlPlane silently passes")
	}
	var sawQMWarning bool
	for _, w := range report.Warnings {
		if w.Subject == "control-plane.quartermaster" && strings.Contains(w.Detail, "Could not resolve Quartermaster") {
			sawQMWarning = true
			break
		}
	}
	if !sawQMWarning {
		t.Fatalf("expected a Quartermaster resolution warning; got %+v", report.Warnings)
	}
}

// TestBuildControlPlaneReportSilencesOptionalResolutionFailuresWithoutSession
// locks the read-only-command policy: doctor and status (sess=nil) tolerate
// missing Commodore/Purser entries silently because those are optional for
// non-provisioning use. Only Quartermaster is mandatory.
//
// The context carries a tight deadline because ControlPlaneReadiness will
// build a Quartermaster gRPC client and invoke ListClusters; the unreachable
// test address would otherwise block on WaitForReady. Surface warnings come
// from the client connection failing inside the deadline, which is fine —
// this test only asserts on subjects that should be absent.
func TestBuildControlPlaneReportSilencesOptionalResolutionFailuresWithoutSession(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"core-1": {ExternalIP: "10.0.0.1"},
		},
		Services: map[string]inventory.ServiceConfig{
			// Quartermaster present; Commodore and Purser intentionally absent.
			"quartermaster": {Enabled: true, Host: "core-1", GRPCPort: 19002},
		},
	}
	runtimeData := map[string]any{
		"system_tenant_id": "tenant-1",
		"service_token":    "secret",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	report := buildControlPlaneReport(ctx, manifest, runtimeData, nil)

	for _, w := range report.Warnings {
		if w.Subject == "control-plane.commodore" || w.Subject == "control-plane.purser" {
			t.Fatalf("read-only callers must not emit %s resolution warnings; got %+v", w.Subject, report.Warnings)
		}
	}
}

// TestEndpointResolutionWarningsPolicy pins the per-caller policy: read-only
// commands (sess=nil) only flag the mandatory Quartermaster endpoint, while
// provisioning (sess!=nil) flags every failure since each one will block a
// real downstream call.
func TestEndpointResolutionWarningsPolicy(t *testing.T) {
	qmErr := errors.New("qm resolution failed")
	commErr := errors.New("commodore resolution failed")
	purserErr := errors.New("purser resolution failed")

	noSession := endpointResolutionWarnings(nil, qmErr, commErr, purserErr)
	if len(noSession) != 1 {
		t.Fatalf("nil session should yield exactly 1 warning (QM only); got %d: %+v", len(noSession), noSession)
	}
	if noSession[0].Subject != "control-plane.quartermaster" {
		t.Fatalf("nil-session warning should be Quartermaster; got subject %q", noSession[0].Subject)
	}

	sess := &remoteaccess.Session{}
	withSession := endpointResolutionWarnings(sess, qmErr, commErr, purserErr)
	if len(withSession) != 3 {
		t.Fatalf("non-nil session should yield all 3 warnings; got %d: %+v", len(withSession), withSession)
	}

	// Nil errors must not produce warnings regardless of session.
	if got := endpointResolutionWarnings(sess, nil, nil, nil); len(got) != 0 {
		t.Fatalf("no errors should yield no warnings; got %+v", got)
	}
}

func TestBatchContainsServiceMatchesTaskType(t *testing.T) {
	batch := []*orchestrator.Task{
		{Name: "yugabyte-node-1", Type: "yugabyte", ServiceID: "postgres"},
	}
	if !batchContainsService(batch, "yugabyte") {
		t.Fatal("expected batchContainsService to match task type for Yugabyte nodes")
	}
}

// TestBuildServiceEnvVarsAggregatorPinnedServicesIgnoreHostRegion proves that
// periscope-ingest, periscope-metering, purser, periscope-query, and commodore
// bind aggregator Kafka and must run in the aggregator region: a placement in
// another region is rejected instead of silently sending their consumer or
// producer traffic across the WAN to central Kafka, ClickHouse, and billing.
func TestBuildServiceEnvVarsAggregatorPinnedServicesStayInAggregatorRegion(t *testing.T) {
	manifest := threeRegionKafkaManifest()

	pinned := []string{"periscope-ingest", "periscope-metering", "purser", "periscope-query", "commodore"}
	for _, svc := range pinned {
		task := &orchestrator.Task{Type: svc, ServiceID: svc, Host: "regional-eu-1"}
		env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
		if err != nil {
			t.Fatalf("buildServiceEnvVars(%s on regional-eu-1): %v", svc, err)
		}
		if env["KAFKA_CLUSTER_ID"] != "eu-kafka" {
			t.Fatalf("%s: KAFKA_CLUSTER_ID = %q, want eu-kafka (aggregator)", svc, env["KAFKA_CLUSTER_ID"])
		}
		if !strings.Contains(env["KAFKA_BROKERS"], "regional-eu-1") {
			t.Fatalf("%s: KAFKA_BROKERS = %q, want aggregator brokers", svc, env["KAFKA_BROKERS"])
		}

		for _, host := range []string{"regional-us-1", "regional-ap-1"} {
			_, err := buildServiceEnvVars(&orchestrator.Task{Type: svc, ServiceID: svc, Host: host}, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
			if err == nil || !strings.Contains(err.Error(), `binds the aggregator Kafka in region "eu-west"`) {
				t.Fatalf("%s on %s err = %v, want aggregator-region placement rejection", svc, host, err)
			}
		}
	}
}

// TestBuildServiceEnvVarsSignalmanPerInstanceKafkaIdentity proves the
// provisioner-owned per-replica group/client/reset env: each signalman host
// gets a unique stable KAFKA_GROUP_ID derived from the hostname, and reset
// is forced to latest so a fresh group doesn't replay retained history to
// live clients.
func TestBuildServiceEnvVarsSignalmanPerInstanceKafkaIdentity(t *testing.T) {
	manifest := threeRegionKafkaManifest()

	envByHost := map[string]map[string]string{}
	for _, host := range []string{"regional-us-1", "regional-us-2", "regional-us-3"} {
		task := &orchestrator.Task{Type: "signalman", ServiceID: "signalman", Host: host}
		env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
		if err != nil {
			t.Fatalf("buildServiceEnvVars signalman on %s: %v", host, err)
		}
		envByHost[host] = env
	}

	seenGroups := map[string]string{}
	for host, env := range envByHost {
		want := "signalman-" + host
		if env["KAFKA_GROUP_ID"] != want {
			t.Errorf("%s: KAFKA_GROUP_ID = %q, want %q", host, env["KAFKA_GROUP_ID"], want)
		}
		if env["KAFKA_CLIENT_ID"] != want {
			t.Errorf("%s: KAFKA_CLIENT_ID = %q, want %q", host, env["KAFKA_CLIENT_ID"], want)
		}
		if env["KAFKA_CONSUME_RESET_OFFSET"] != "latest" {
			t.Errorf("%s: KAFKA_CONSUME_RESET_OFFSET = %q, want latest", host, env["KAFKA_CONSUME_RESET_OFFSET"])
		}
		if prevHost, dup := seenGroups[env["KAFKA_GROUP_ID"]]; dup {
			t.Errorf("KAFKA_GROUP_ID collision: %s and %s both → %s", host, prevHost, env["KAFKA_GROUP_ID"])
		}
		seenGroups[env["KAFKA_GROUP_ID"]] = host
	}

	// Stability across reruns: same host, same env.
	again, err := buildServiceEnvVars(&orchestrator.Task{Type: "signalman", ServiceID: "signalman", Host: "regional-us-1"}, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if again["KAFKA_GROUP_ID"] != envByHost["regional-us-1"]["KAFKA_GROUP_ID"] {
		t.Fatalf("signalman group not stable across reruns")
	}
}

// TestBuildServiceEnvVarsBridgeUsesLocalSignalman proves Bridge dials its own
// region's Signalman through mesh DNS and carries no per-region address map.
func TestBuildServiceEnvVarsBridgeUsesLocalSignalman(t *testing.T) {
	manifest := threeRegionKafkaManifest()

	task := &orchestrator.Task{Type: "bridge", ServiceID: "bridge", Host: "regional-eu-1"}
	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars bridge: %v", err)
	}

	if got := env["SIGNALMAN_GRPC_ADDR"]; got != "signalman.internal:19005" {
		t.Fatalf("SIGNALMAN_GRPC_ADDR = %q, want service DNS", got)
	}
	for _, key := range []string{"SIGNALMAN_GRPC_ADDRS", "SIGNALMAN_GRPC_ADDR_BY_REGION", "SIGNALMAN_GRPC_ADDRS_BY_REGION"} {
		if got := env[key]; got != "" {
			t.Fatalf("%s = %q, want unset; Bridge routes every subscription to local Signalman", key, got)
		}
	}
}

func TestBuildServiceEnvVarsBridgeRegionalHostIncludesControlPlaneGRPCDeps(t *testing.T) {
	manifest := threeRegionKafkaManifest()
	manifest.Hosts["central-eu-1"] = inventory.Host{WireguardIP: "10.88.10.10", Labels: map[string]string{"region": "eu-west"}}
	for _, svc := range []string{"bridge", "commodore", "quartermaster", "purser", "periscope-query", "decklog"} {
		manifest.Services[svc] = inventory.ServiceConfig{Enabled: true, Host: "central-eu-1"}
	}

	task := &orchestrator.Task{Type: "bridge", ServiceID: "bridge", Host: "regional-eu-2", ClusterID: "eu-kafka"}
	env, err := buildServiceEnvVars(task, manifest, map[string]any{}, "", "", testLoadSharedEnv(t, manifest), nil, "native")
	if err != nil {
		t.Fatalf("buildServiceEnvVars bridge: %v", err)
	}

	for _, key := range []string{
		"COMMODORE_GRPC_ADDR",
		"PERISCOPE_GRPC_ADDR",
		"PURSER_GRPC_ADDR",
		"QUARTERMASTER_GRPC_ADDR",
		"SIGNALMAN_GRPC_ADDR",
		"DECKLOG_GRPC_ADDR",
	} {
		if env[key] == "" {
			t.Fatalf("%s missing from regional bridge env", key)
		}
	}
}

func TestMissingRequiredGeneratedEnvBridgeRequiresEnabledDeps(t *testing.T) {
	manifest := threeRegionKafkaManifest()
	manifest.Profile = "production"
	manifest.Services["bridge"] = inventory.ServiceConfig{Enabled: true, Host: "regional-eu-2"}
	for _, svc := range []string{"commodore", "periscope-query", "purser", "quartermaster", "decklog"} {
		manifest.Services[svc] = inventory.ServiceConfig{Enabled: true, Host: "regional-eu-1"}
	}

	missing := missingRequiredGeneratedEnv(manifest, "bridge", map[string]string{})
	if !slices.Contains(missing, "COMMODORE_GRPC_ADDR") {
		t.Fatalf("missing generated env = %v, want COMMODORE_GRPC_ADDR", missing)
	}
}

// threeRegionKafkaManifest builds an EU(aggregator)+US+AP-south topology with
// 3 signalman replicas per region — the shape this hardening pass is designed
// to support before the APAC media cell actually ships.
func threeRegionKafkaManifest() *inventory.Manifest {
	mk := func(ip string, region string) inventory.Host {
		return inventory.Host{WireguardIP: ip, Labels: map[string]string{"region": region}}
	}
	return &inventory.Manifest{
		Profile:    "dev",
		RootDomain: "frameworks.network",
		Hosts: map[string]inventory.Host{
			"regional-eu-1": mk("10.88.0.11", "eu-west"),
			"regional-eu-2": mk("10.88.0.12", "eu-west"),
			"regional-eu-3": mk("10.88.0.13", "eu-west"),
			"regional-us-1": mk("10.88.1.11", "us-east"),
			"regional-us-2": mk("10.88.1.12", "us-east"),
			"regional-us-3": mk("10.88.1.13", "us-east"),
			"regional-ap-1": mk("10.88.2.11", "ap-south"),
			"regional-ap-2": mk("10.88.2.12", "ap-south"),
			"regional-ap-3": mk("10.88.2.13", "ap-south"),
		},
		Services: map[string]inventory.ServiceConfig{
			"signalman": {
				Enabled: true,
				Hosts: []string{
					"regional-eu-1", "regional-eu-2", "regional-eu-3",
					"regional-us-1", "regional-us-2", "regional-us-3",
					"regional-ap-1", "regional-ap-2", "regional-ap-3",
				},
			},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Kafka: &inventory.KafkaConfig{
				Enabled:   true,
				ClusterID: "eu-kafka",
				RegionID:  "eu-west",
				Role:      "aggregator",
				Brokers: []inventory.KafkaBroker{
					{Host: "regional-eu-1", ID: 1, Port: 9092},
					{Host: "regional-eu-2", ID: 2, Port: 9092},
					{Host: "regional-eu-3", ID: 3, Port: 9092},
				},
				Regional: []inventory.RegionalKafkaCluster{
					{
						RegionID:  "us-east",
						Role:      "regional",
						ClusterID: "us-kafka",
						Brokers: []inventory.KafkaBroker{
							{Host: "regional-us-1", ID: 11, Port: 9092},
							{Host: "regional-us-2", ID: 12, Port: 9092},
							{Host: "regional-us-3", ID: 13, Port: 9092},
						},
					},
					{
						RegionID:  "ap-south",
						Role:      "regional",
						ClusterID: "ap-kafka",
						Brokers: []inventory.KafkaBroker{
							{Host: "regional-ap-1", ID: 21, Port: 9092},
							{Host: "regional-ap-2", ID: 22, Port: 9092},
							{Host: "regional-ap-3", ID: 23, Port: 9092},
						},
					},
				},
			},
		},
	}
}

func TestBuildServiceEnvVarsInjectsResolvedSystemTenant(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "dev"}
	task := &orchestrator.Task{Type: "skipper", ServiceID: "skipper"}
	env, err := buildServiceEnvVars(task, manifest, map[string]any{
		"system_tenant_id": "11111111-2222-3333-4444-555555555555",
	}, "", "", map[string]string{
		"SYSTEM_TENANT_ID": "00000000-0000-0000-0000-000000000001",
	}, nil, "native")
	if err != nil {
		t.Fatal(err)
	}
	if got := env["SYSTEM_TENANT_ID"]; got != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("SYSTEM_TENANT_ID = %q, want Quartermaster-resolved identity", got)
	}
}

func TestRestrictClusterAccessSecrets(t *testing.T) {
	tests := []struct {
		service             string
		wantMaterialization bool
		wantBalancer        bool
		wantAuthoritySigner bool
		wantAuthorityTrust  bool
		wantSealRecipients  bool
		wantSealPrivate     bool
		wantFundingKey      bool
	}{
		{service: "quartermaster", wantMaterialization: true},
		{service: "purser", wantMaterialization: true, wantFundingKey: true},
		{service: "foghorn", wantBalancer: true, wantAuthorityTrust: true, wantSealPrivate: true},
		{service: "commodore", wantAuthoritySigner: true, wantSealRecipients: true},
		{service: "helmsman"},
	}
	for _, test := range tests {
		t.Run(test.service, func(t *testing.T) {
			env := map[string]string{
				"CLUSTER_ACCESS_MATERIALIZATION_SECRET":       "materialize",
				"FOGHORN_BALANCER_CAPABILITY_SECRET":          "balance",
				"MEDIA_AUTHORITY_SIGNING_KEY_ID":              "current",
				"MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64": "private",
				"MEDIA_AUTHORITY_TRUST_SET":                   "trust",
				"MEDIA_AUTHORITY_SEAL_ROOT_SECRET":            "root",
				"MEDIA_AUTHORITY_SEAL_RECIPIENTS":             "recipients",
				"MEDIA_AUTHORITY_SEAL_KEY_ID":                 "seal-key",
				"MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64":    "seal-private",
				"X402_GAS_WALLET_PRIVKEY":                     "funding-private",
			}
			restrictClusterAccessSecrets(test.service, env)
			_, hasMaterialization := env["CLUSTER_ACCESS_MATERIALIZATION_SECRET"]
			_, hasBalancer := env["FOGHORN_BALANCER_CAPABILITY_SECRET"]
			_, hasSignerID := env["MEDIA_AUTHORITY_SIGNING_KEY_ID"]
			_, hasSignerKey := env["MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64"]
			_, hasTrust := env["MEDIA_AUTHORITY_TRUST_SET"]
			_, hasRecipients := env["MEDIA_AUTHORITY_SEAL_RECIPIENTS"]
			_, hasSealKey := env["MEDIA_AUTHORITY_SEAL_KEY_ID"]
			_, hasSealPrivate := env["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"]
			_, hasSealRoot := env["MEDIA_AUTHORITY_SEAL_ROOT_SECRET"]
			_, hasFundingKey := env["X402_GAS_WALLET_PRIVKEY"]
			if hasMaterialization != test.wantMaterialization || hasBalancer != test.wantBalancer || hasSignerID != test.wantAuthoritySigner || hasSignerKey != test.wantAuthoritySigner || hasTrust != test.wantAuthorityTrust || hasRecipients != test.wantSealRecipients || hasSealKey != test.wantSealPrivate || hasSealPrivate != test.wantSealPrivate || hasSealRoot || hasFundingKey != test.wantFundingKey {
				t.Fatalf("rendered secrets materialization=%v balancer=%v signer=%v/%v trust=%v recipients=%v seal=%v/%v root=%v funding=%v", hasMaterialization, hasBalancer, hasSignerID, hasSignerKey, hasTrust, hasRecipients, hasSealKey, hasSealPrivate, hasSealRoot, hasFundingKey)
			}
		})
	}
}

func TestRenderMediaAuthoritySealEnvScopesKeysByControlCell(t *testing.T) {
	manifest := &inventory.Manifest{Profile: "dev", Clusters: map[string]inventory.ClusterConfig{
		"media-a": {Cell: "cell-a", ControlCell: "cell-a", EligibleServingCells: []string{"cell-a", "cell-c"}},
		"edge-b":  {Cell: "data-b", ControlCell: "cell-b"},
	}, Services: map[string]inventory.ServiceConfig{
		"foghorn-a": {Enabled: true, Deploy: "foghorn", Cluster: "media-a"},
		"foghorn-b": {Enabled: true, Deploy: "foghorn", Cluster: "edge-b"},
	}}
	root := strings.Repeat("ab", 32)
	commodoreEnv := map[string]string{"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": root}
	if err := renderMediaAuthoritySealEnv(&orchestrator.Task{Name: "commodore", Type: "commodore"}, manifest, "commodore", commodoreEnv); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(commodoreEnv["MEDIA_AUTHORITY_SEAL_RECIPIENTS"], `"cell-a"`) || !strings.Contains(commodoreEnv["MEDIA_AUTHORITY_SEAL_RECIPIENTS"], `"cell-b"`) || !strings.Contains(commodoreEnv["MEDIA_AUTHORITY_SEAL_RECIPIENTS"], `"cell-c"`) {
		t.Fatalf("Commodore recipient map = %q", commodoreEnv["MEDIA_AUTHORITY_SEAL_RECIPIENTS"])
	}
	foghornA := map[string]string{"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": root, "FOGHORN_STATE_ENCRYPTION_KEY": strings.Repeat("cd", 32)}
	foghornB := map[string]string{"MEDIA_AUTHORITY_SEAL_ROOT_SECRET": root, "FOGHORN_STATE_ENCRYPTION_KEY": strings.Repeat("cd", 32)}
	if err := renderMediaAuthoritySealEnv(&orchestrator.Task{Name: "foghorn-a", Type: "foghorn", ClusterID: "media-a"}, manifest, "foghorn", foghornA); err != nil {
		t.Fatal(err)
	}
	if err := renderMediaAuthoritySealEnv(&orchestrator.Task{Name: "foghorn-b", Type: "foghorn", ClusterID: "edge-b"}, manifest, "foghorn", foghornB); err != nil {
		t.Fatal(err)
	}
	if foghornA["MEDIA_AUTHORITY_SEAL_KEY_ID"] == "" || foghornB["MEDIA_AUTHORITY_SEAL_KEY_ID"] == "" || foghornA["MEDIA_AUTHORITY_SEAL_KEY_ID"] == foghornB["MEDIA_AUTHORITY_SEAL_KEY_ID"] {
		t.Fatalf("Foghorn cell keys were not isolated: a=%q b=%q", foghornA["MEDIA_AUTHORITY_SEAL_KEY_ID"], foghornB["MEDIA_AUTHORITY_SEAL_KEY_ID"])
	}
}

func TestMediaAuthorityControlCellsIgnoreClustersWithoutFoghorn(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"media-a":      {ControlCell: "cell-a"},
			"storage-only": {ControlCell: "storage-cell"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-a": {Enabled: true, Deploy: "foghorn", Cluster: "media-a"},
		},
	}
	if got := mediaAuthorityControlCells(manifest); !slices.Equal(got, []string{"cell-a"}) {
		t.Fatalf("recipient cells = %v, want only deployed Foghorn cell", got)
	}
}

func TestMediaAuthorityTaskControlCellRejectsUnknownClusterEvenWithOneCell(t *testing.T) {
	manifest := &inventory.Manifest{Clusters: map[string]inventory.ClusterConfig{
		"media-a": {ControlCell: "cell-a"},
	}}
	task := &orchestrator.Task{Name: "foghorn-typo", Type: "foghorn", ClusterID: "media-typo"}
	if got := mediaAuthorityTaskControlCell(task, manifest, []string{"cell-a"}); got != "" {
		t.Fatalf("unknown task cluster inherited cell %q", got)
	}
}

func TestValidateMediaAuthorityRecipientCellsRejectsUndeployableEligibleCell(t *testing.T) {
	manifest := &inventory.Manifest{
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {ControlCell: "cell-a", EligibleServingCells: []string{"cell-b"}},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-a": {Enabled: true, Deploy: "foghorn", Cluster: "media-a"},
		},
	}
	if err := validateMediaAuthorityRecipientCells(manifest, mediaAuthorityControlCells(manifest)); err == nil || !strings.Contains(err.Error(), "cell-b") {
		t.Fatalf("undeployable eligible recipient was accepted: %v", err)
	}
}

func TestProductionServiceRenderScopesMediaAuthorityMaterial(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Clusters: map[string]inventory.ClusterConfig{
			"media-a": {Cell: "cell-a", ControlCell: "cell-a"},
			"media-b": {Cell: "cell-b", ControlCell: "cell-b"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn-a": {Enabled: true, Deploy: "foghorn", Cluster: "media-a"},
			"foghorn-b": {Enabled: true, Deploy: "foghorn", Cluster: "media-b"},
		},
	}
	shared := map[string]string{
		"DATABASE_HOST":                               "postgres.internal",
		"DATABASE_PASSWORD":                           "database-password",
		"MEDIA_AUTHORITY_SIGNING_KEY_ID":              "signer-1",
		"MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64": "signing-private",
		"MEDIA_AUTHORITY_TRUST_SET":                   `{"signer-1":"signing-public"}`,
		"MEDIA_AUTHORITY_SEAL_ROOT_SECRET":            strings.Repeat("ab", 32),
		"FOGHORN_STATE_ENCRYPTION_KEY":                strings.Repeat("cd", 32),
	}
	build := func(service, cluster string) map[string]string {
		env, err := buildServiceEnvVars(&orchestrator.Task{
			Name: service + "@host", Type: service, ServiceID: service, Host: "host", ClusterID: cluster, Phase: orchestrator.PhaseApplications,
		}, manifest, map[string]any{}, "", "", shared, nil, "native")
		if err != nil {
			t.Fatalf("render %s: %v", service, err)
		}
		if _, ok := env["MEDIA_AUTHORITY_SEAL_ROOT_SECRET"]; ok {
			t.Fatalf("%s retained the seal root", service)
		}
		return env
	}
	commodore := build("commodore", "")
	if commodore["MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64"] == "" || commodore["MEDIA_AUTHORITY_SEAL_RECIPIENTS"] == "" || commodore["MEDIA_AUTHORITY_TRUST_SET"] != "" || commodore["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] != "" {
		t.Fatalf("Commodore authority material is incorrectly scoped: signer=%v recipients=%v trust=%v seal_private=%v",
			commodore["MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64"] != "", commodore["MEDIA_AUTHORITY_SEAL_RECIPIENTS"] != "", commodore["MEDIA_AUTHORITY_TRUST_SET"] != "", commodore["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] != "")
	}
	foghornA := build("foghorn", "media-a")
	foghornB := build("foghorn", "media-b")
	for name, env := range map[string]map[string]string{"foghorn-a": foghornA, "foghorn-b": foghornB} {
		if env["MEDIA_AUTHORITY_TRUST_SET"] == "" || env["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] == "" || env["MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64"] != "" || env["MEDIA_AUTHORITY_SEAL_RECIPIENTS"] != "" {
			t.Fatalf("%s authority material is incorrectly scoped", name)
		}
	}
	if foghornA["MEDIA_AUTHORITY_SEAL_KEY_ID"] == foghornB["MEDIA_AUTHORITY_SEAL_KEY_ID"] || foghornA["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] == foghornB["MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"] {
		t.Fatal("production Foghorn tasks received shared cross-cell seal material")
	}
	helmsman := build("helmsman", "media-a")
	for _, key := range []string{"MEDIA_AUTHORITY_SIGNING_PRIVATE_KEY_PEM_B64", "MEDIA_AUTHORITY_TRUST_SET", "MEDIA_AUTHORITY_SEAL_RECIPIENTS", "MEDIA_AUTHORITY_SEAL_PRIVATE_KEY_PEM_B64"} {
		if helmsman[key] != "" {
			t.Fatalf("Helmsman received %s", key)
		}
	}
}
