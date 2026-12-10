package cmd

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/cli/pkg/detect"
	"frameworks/cli/pkg/gitops"
	"frameworks/cli/pkg/inventory"
	"frameworks/cli/pkg/orchestrator"
)

func TestClusterRuntimeDataIncludesInternalPKI(t *testing.T) {
	original := releaseResolveSystemTenantIDFn
	t.Cleanup(func() { releaseResolveSystemTenantIDFn = original })
	releaseResolveSystemTenantIDFn = func(context.Context, *resolvedCluster) (string, error) { return "system-tenant", nil }
	rootCert, _, intermediateCert, intermediateKey := genTestInternalCA(t)
	intermediateKeyDER, err := x509.MarshalECPrivateKey(intermediateKey)
	if err != nil {
		t.Fatalf("marshal intermediate key: %v", err)
	}
	encode := func(blockType string, der []byte) string {
		return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}))
	}
	sharedEnv := map[string]string{
		"SERVICE_TOKEN": "service-token",
		"NAVIGATOR_INTERNAL_CA_ROOT_CERT_PEM_B64":         encode("CERTIFICATE", rootCert.Raw),
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_CERT_PEM_B64": encode("CERTIFICATE", intermediateCert.Raw),
		"NAVIGATOR_INTERNAL_CA_INTERMEDIATE_KEY_PEM_B64":  encode("EC PRIVATE KEY", intermediateKeyDER),
	}
	manifest := &inventory.Manifest{
		Profile:    "production",
		RootDomain: "frameworks.network",
		Services: map[string]inventory.ServiceConfig{
			"navigator": {Enabled: true},
			"lookout":   {Enabled: true},
		},
	}

	rc := resolvedClusterWithEnv(manifest, sharedEnv)
	rc.Source = inventory.SourceContext
	rc.ContextSystemTenantID = "system-tenant"
	runtimeData, err := rc.RuntimeData(context.Background(), "")
	if err != nil {
		t.Fatalf("RuntimeData: %v", err)
	}
	if runtimeData["service_token"] != "service-token" || runtimeData["system_tenant_id"] != "system-tenant" {
		t.Fatalf("upgrade runtime identities = %#v", runtimeData)
	}
	pki, ok := runtimeData["internal_pki_bootstrap"].(*internalPKIBootstrap)
	if !ok || pki == nil {
		t.Fatalf("upgrade runtime data missing internal PKI: %#v", runtimeData)
	}
	if _, _, err := pki.issueLeaf("lookout", "", "central-eu-1", manifest.RootDomain, inventory.Host{Name: "central-eu-1"}); err != nil {
		t.Fatalf("issue Lookout leaf from upgrade runtime PKI: %v", err)
	}
}

func TestUpgradeTaskConfigEnforcesLivepeerProductionValidation(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "production",
		Hosts: map[string]inventory.Host{
			"media-1": {Name: "media-1", Cluster: "media-eu"},
		},
		Clusters: map[string]inventory.ClusterConfig{"media-eu": {}},
		Services: map[string]inventory.ServiceConfig{
			"livepeer-gateway": {
				Enabled: true, Host: "media-1", Cluster: "media-eu", Mode: "native",
				Config: map[string]string{"http_addr": "0.0.0.0:8935"},
			},
			"foghorn": {Enabled: true, Host: "media-1", Cluster: "media-eu"},
		},
	}
	task := &orchestrator.Task{
		Name: "livepeer-gateway", Type: "livepeer-gateway", ServiceID: "livepeer-gateway",
		Host: "media-1", ClusterID: "media-eu", Phase: orchestrator.PhaseApplications,
	}
	_, err := buildTaskConfig(task, manifest, gatewayRuntimeData(), true, "", map[string]string{}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "http_addr to bind loopback") {
		t.Fatalf("upgrade builder accepted public Livepeer HTTP bind: %v", err)
	}
}

func TestWaitForHealthRetriesUntilSuccess(t *testing.T) {
	var attempts int32
	check := func() error {
		count := atomic.AddInt32(&attempts, 1)
		if count < 3 {
			return errors.New("not ready")
		}
		return nil
	}

	if err := waitForHealth(context.Background(), check, 5*time.Millisecond, 50*time.Millisecond); err != nil {
		t.Fatalf("expected health check to succeed, got error: %v", err)
	}
}

func TestWaitForHealthTimeout(t *testing.T) {
	errSentinel := errors.New("still failing")
	check := func() error {
		return errSentinel
	}

	err := waitForHealth(context.Background(), check, 5*time.Millisecond, 30*time.Millisecond)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !errors.Is(err, errSentinel) {
		t.Fatalf("expected sentinel error, got: %v", err)
	}
}

func TestCollectUpgradeableServices_DeduplicatesMultiHost(t *testing.T) {
	plan := &orchestrator.ExecutionPlan{
		Batches: [][]*orchestrator.Task{
			{
				{Name: "privateer-mesh-host-a", ServiceID: "privateer", InstanceID: "host-a", Phase: orchestrator.PhaseMesh},
				{Name: "privateer-mesh-host-b", ServiceID: "privateer", InstanceID: "host-b", Phase: orchestrator.PhaseMesh},
			},
			{
				{Name: "postgres", ServiceID: "postgres", Phase: orchestrator.PhaseInfrastructure},
				{Name: "kafka", ServiceID: "kafka", Phase: orchestrator.PhaseInfrastructure},
			},
			{
				{Name: "bridge@host-a", ServiceID: "bridge", InstanceID: "host-a", Phase: orchestrator.PhaseApplications},
				{Name: "bridge@host-b", ServiceID: "bridge", InstanceID: "host-b", Phase: orchestrator.PhaseApplications},
				{Name: "commodore", ServiceID: "commodore", Phase: orchestrator.PhaseApplications},
			},
		},
	}

	got := collectUpgradeableServices(plan)
	want := []string{"bridge", "commodore"}

	if len(got) != len(want) {
		t.Fatalf("expected %d services, got %d: %v", len(want), len(got), got)
	}
	for i, s := range want {
		if got[i] != s {
			t.Errorf("service[%d]: expected %q, got %q", i, s, got[i])
		}
	}
}

func TestCollectUpgradeableServices_SkipsPrivateerMeshRole(t *testing.T) {
	plan := &orchestrator.ExecutionPlan{
		Batches: [][]*orchestrator.Task{
			{
				{Name: "privateer", ServiceID: "privateer", Phase: orchestrator.PhaseApplications},
				{Name: "bridge", ServiceID: "bridge", Phase: orchestrator.PhaseApplications},
			},
		},
	}

	got := collectUpgradeableServices(plan)
	if len(got) != 1 {
		t.Fatalf("expected 1 service, got %d: %v", len(got), got)
	}
	if got[0] != "bridge" {
		t.Fatalf("expected [bridge], got %v", got)
	}
}

func TestCollectUpgradeableServices_PreservesMeteringCutoverOrder(t *testing.T) {
	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{"central-1": {ExternalIP: "10.0.0.1"}},
		Services: map[string]inventory.ServiceConfig{
			"periscope-metering": {Enabled: true, Host: "central-1"},
			"purser":             {Enabled: true, Host: "central-1"},
			"periscope-query":    {Enabled: true, Host: "central-1"},
		},
	}
	plan, err := orchestrator.NewPlanner(manifest).Plan(context.Background(), orchestrator.ProvisionOptions{Phase: orchestrator.PhaseApplications})
	if err != nil {
		t.Fatal(err)
	}
	got := collectUpgradeableServices(plan)
	want := []string{"periscope-query", "purser", "periscope-metering"}
	if len(got) != len(want) {
		t.Fatalf("upgrade services = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("upgrade services = %v, want %v", got, want)
		}
	}
}

// TestResolveUpgradeHosts_MultiReplicaAppReturnsAllHosts pins that `cluster upgrade` (and `--all`) resolves EVERY
// replica of an HA service, not just the first host — otherwise an upgrade would leave stale replicas behind. A
// two-Foghorn / two-Chandler cluster must resolve to every replica, in manifest order, while single-primary
// infrastructure still resolves to exactly one host.
func TestResolveUpgradeHosts_MultiReplicaAppReturnsAllHosts(t *testing.T) {
	t.Parallel()

	manifest := &inventory.Manifest{
		Hosts: map[string]inventory.Host{
			"edge-a": {Name: "edge-a", ExternalIP: "10.0.0.1", Cluster: "media-us"},
			"edge-b": {Name: "edge-b", ExternalIP: "10.0.0.2", Cluster: "media-us"},
			"db-a":   {Name: "db-a", ExternalIP: "10.0.0.9", Cluster: "core"},
		},
		Services: map[string]inventory.ServiceConfig{
			"foghorn":   {Enabled: true, Hosts: []string{"edge-a", "edge-b"}},
			"chandler":  {Enabled: true, Hosts: []string{"edge-a", "edge-b"}},
			"privateer": {Enabled: true},
			"disabled":  {Enabled: false, Hosts: []string{"edge-a"}},
		},
		Infrastructure: inventory.InfrastructureConfig{
			Postgres: &inventory.PostgresConfig{Enabled: true, Host: "db-a"},
		},
	}

	privateerHosts, privateerFound := resolveUpgradeHosts(manifest, "privateer")
	if !privateerFound {
		t.Fatal("privateer: expected hostless service to resolve effective hosts")
	}
	privateerNames := make([]string, 0, len(privateerHosts))
	for _, h := range privateerHosts {
		privateerNames = append(privateerNames, h.Name)
	}
	if got, want := strings.Join(privateerNames, ","), "db-a,edge-a,edge-b"; got != want {
		t.Fatalf("privateer: expected effective hosts %s, got %s", want, got)
	}

	for _, svc := range []string{"foghorn", "chandler"} {
		hosts, found := resolveUpgradeHosts(manifest, svc)
		if !found {
			t.Fatalf("%s: expected to resolve hosts", svc)
		}
		got := []string{}
		for _, h := range hosts {
			got = append(got, h.Name)
		}
		if len(got) != 2 || got[0] != "edge-a" || got[1] != "edge-b" {
			t.Fatalf("%s: expected [edge-a edge-b] in order, got %v", svc, got)
		}
	}

	// Single-primary infrastructure resolves to exactly one host.
	pgHosts, pgFound := resolveUpgradeHosts(manifest, "postgres")
	if !pgFound || len(pgHosts) != 1 || pgHosts[0].Name != "db-a" {
		t.Fatalf("postgres: expected single host [db-a], got found=%v hosts=%v", pgFound, pgHosts)
	}

	// A disabled service resolves to nothing.
	if _, found := resolveUpgradeHosts(manifest, "disabled"); found {
		t.Fatalf("disabled: expected no hosts")
	}

	// An unknown service resolves to nothing.
	if _, found := resolveUpgradeHosts(manifest, "does-not-exist"); found {
		t.Fatalf("unknown: expected no hosts")
	}
}

func TestUpgradeRollbackSupported(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		version string
		mode    string
		want    bool
	}{
		{name: "native", version: "v0.2.69", mode: "native", want: true},
		{name: "docker", version: "v0.2.69", mode: "docker", want: true},
		{name: "missing version", version: "", mode: "native", want: false},
		{name: "unknown mode", version: "v0.2.69", mode: "unknown", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := upgradeRollbackSupported(tt.version, tt.mode); got != tt.want {
				t.Fatalf("upgradeRollbackSupported(%q,%q)=%v, want %v", tt.version, tt.mode, got, tt.want)
			}
		})
	}
}

func TestDeployedArtifactMatchesUsesDockerDigest(t *testing.T) {
	t.Parallel()
	target := &gitops.ServiceInfo{Version: "v0.3.0", Digest: "sha256:new"}
	tests := []struct {
		name  string
		state *detect.ServiceState
		want  bool
	}{
		{
			name: "exact digest",
			state: &detect.ServiceState{Version: "v0.3.0", Mode: "docker", Metadata: map[string]string{
				"image": "registry.example/foredeck:v0.3.0@sha256:new",
			}},
			want: true,
		},
		{
			name: "same tag stale digest",
			state: &detect.ServiceState{Version: "v0.3.0", Mode: "docker", Metadata: map[string]string{
				"image": "registry.example/foredeck:v0.3.0@sha256:old",
			}},
			want: false,
		},
		{
			name:  "same tag unknown digest",
			state: &detect.ServiceState{Version: "v0.3.0", Mode: "docker", Metadata: map[string]string{}},
			want:  false,
		},
		{
			name:  "native version identity",
			state: &detect.ServiceState{Version: "v0.3.0", Mode: "native"},
			want:  true,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := deployedArtifactMatches(tt.state, target); got != tt.want {
				t.Fatalf("deployedArtifactMatches()=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestClassifyUpgradeFirstInstall(t *testing.T) {
	t.Parallel()

	if first, err := classifyUpgradeFirstInstall(&detect.ServiceState{Exists: true}, false, "svc", "host-a"); err != nil || first {
		t.Fatalf("existing service classified as first install: first=%v err=%v", first, err)
	}
	if _, err := classifyUpgradeFirstInstall(&detect.ServiceState{Exists: false}, false, "svc", "host-a"); err == nil || !strings.Contains(err.Error(), "cluster release apply") {
		t.Fatalf("direct upgrade must reject a missing service with release remediation: %v", err)
	}
	if first, err := classifyUpgradeFirstInstall(&detect.ServiceState{Exists: false}, true, "svc", "host-a"); err != nil || !first {
		t.Fatalf("release must classify a missing desired service as first install: first=%v err=%v", first, err)
	}
	if _, err := classifyUpgradeFirstInstall(nil, true, "svc", "host-a"); err == nil {
		t.Fatal("nil detector state must fail closed")
	}
}

// TestUpgradeReleaseInfoFindsInfrastructureEntries covers engines a release lists under infrastructure, such as
// Yugabyte: cluster upgrade must find them, because it is the only path allowed to change a joined node's engine.
func TestUpgradeReleaseInfoFindsInfrastructureEntries(t *testing.T) {
	release := &gitops.Manifest{
		Services: []gitops.ServiceEntry{{Name: "commodore", ServiceVersion: "v0.3.10", Image: "img", Digest: "sha256:abc"}},
		Infrastructure: []gitops.InfrastructureEntry{{Name: "yugabyte", Version: "2026.1.1.2", Artifacts: []gitops.Artifact{
			{Arch: "linux-amd64", URL: "https://downloads.yugabyte.com/releases/2026.1.1.2/yb.tar.gz", Checksum: "sha256:488a"},
		}}},
	}
	info, err := upgradeReleaseInfo(release, "yugabyte")
	if err != nil || info.Version != "2026.1.1.2" || info.Binaries["linux-amd64"].Checksum != "sha256:488a" {
		t.Fatalf("yugabyte release info = %+v, %v", info, err)
	}
	if info, err = upgradeReleaseInfo(release, "commodore"); err != nil || info.Version != "v0.3.10" {
		t.Fatalf("service release info = %+v, %v; services must still resolve as services", info, err)
	}
	if _, err = upgradeReleaseInfo(release, "missing"); err == nil {
		t.Fatal("an unknown component resolved")
	}
}

func TestPlannedUpgradeTaskCarriesTheYugabyteNodeIdentity(t *testing.T) {
	manifest := &inventory.Manifest{
		Profile: "dev",
		Hosts: map[string]inventory.Host{
			"db-a": {Name: "db-a", ExternalIP: "10.0.0.1"},
			"db-b": {Name: "db-b", ExternalIP: "10.0.0.2"},
			"db-c": {Name: "db-c", ExternalIP: "10.0.0.3"},
		},
		Infrastructure: inventory.InfrastructureConfig{Postgres: &inventory.PostgresConfig{
			Enabled: true,
			Engine:  "yugabyte",
			Nodes: []inventory.PostgresNode{
				{Host: "db-a", ID: 1},
				{Host: "db-b", ID: 2},
				{Host: "db-c", ID: 3},
			},
		}},
	}
	// The placement zone of a node is derived from this id, so each host must resolve to its own.
	for host, want := range map[string]string{"db-a": "1", "db-b": "2", "db-c": "3"} {
		task, err := plannedUpgradeTask(manifest, "yugabyte", "yugabyte", host)
		if err != nil {
			t.Fatalf("plannedUpgradeTask(%s): %v", host, err)
		}
		if task.InstanceID != want || task.Phase != orchestrator.PhaseInfrastructure {
			t.Fatalf("plannedUpgradeTask(%s) = instance %q phase %v, want instance %q in the infrastructure phase", host, task.InstanceID, task.Phase, want)
		}
	}
	if _, err := plannedUpgradeTask(manifest, "yugabyte", "yugabyte", "unknown"); err == nil {
		t.Fatal("a host outside the universe resolved a task")
	}
}

// A replica already on the target artifact joins the upgrade only when its
// precheck finds a configuration change; a dry run takes the same decision.
func TestReplicaNeedsUpgradeConsultsThePrecheckOnlyOnTheTarget(t *testing.T) {
	calls := 0
	precheck := func(changed bool) func() (bool, error) {
		return func() (bool, error) { calls++; return changed, nil }
	}
	if needed, err := replicaNeedsUpgrade(false, precheck(false)); err != nil || !needed || calls != 0 {
		t.Fatalf("off-target replica: needed=%v err=%v precheck calls=%d; want upgrade without a precheck", needed, err, calls)
	}
	if needed, err := replicaNeedsUpgrade(true, precheck(false)); err != nil || needed || calls != 1 {
		t.Fatalf("converged replica on target: needed=%v err=%v calls=%d; want skip after one precheck", needed, err, calls)
	}
	if needed, err := replicaNeedsUpgrade(true, precheck(true)); err != nil || !needed {
		t.Fatalf("changed config on target: needed=%v err=%v; want converge", needed, err)
	}
	want := errors.New("precheck failed")
	if _, err := replicaNeedsUpgrade(true, func() (bool, error) { return false, want }); !errors.Is(err, want) {
		t.Fatalf("precheck error not returned: %v", err)
	}
}

func TestClusterRuntimeDataDoesNotMaskConfigurationFailure(t *testing.T) {
	rc := resolvedClusterWithEnv(&inventory.Manifest{Profile: "dev", Services: map[string]inventory.ServiceConfig{"quartermaster": {Enabled: true}}}, map[string]string{})
	rc.Source = inventory.SourceContext
	rc.ContextSystemTenantID = "11111111-1111-4111-8111-111111111111"
	data, err := rc.RuntimeData(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "SERVICE_TOKEN is required") || data != nil {
		t.Fatalf("configuration failure masked by saved identity: data=%v err=%v", data, err)
	}
}

func TestClusterRuntimeDataRetainsContextRecoveryWithoutQuartermaster(t *testing.T) {
	original := releaseResolveSystemTenantIDFn
	t.Cleanup(func() { releaseResolveSystemTenantIDFn = original })
	releaseResolveSystemTenantIDFn = func(context.Context, *resolvedCluster) (string, error) {
		return "", status.Error(codes.Unavailable, "Quartermaster down")
	}
	rc := resolvedClusterWithEnv(&inventory.Manifest{Services: map[string]inventory.ServiceConfig{}}, nil)
	rc.Source = inventory.SourceContext
	rc.ContextSystemTenantID = "11111111-1111-4111-8111-111111111111"
	data, err := rc.RuntimeData(context.Background(), "")
	if err != nil || data["system_tenant_id"] != rc.ContextSystemTenantID {
		t.Fatalf("context recovery runtime=%v err=%v", data, err)
	}
}

func TestRecoveryWarnsAndRefusesLivepeerGateway(t *testing.T) {
	original := clusterRuntimeDataFn
	t.Cleanup(func() { clusterRuntimeDataFn = original })
	for _, failure := range []error{status.Error(codes.Unavailable, "Quartermaster unreachable"), &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}} {
		for _, gateway := range []bool{false, true} {
			calls := 0
			clusterRuntimeDataFn = func(_ context.Context, _ *inventory.Manifest, env map[string]string, _ string, _ string) (map[string]any, error) {
				calls++
				if env["SERVICE_TOKEN"] != "fixture" {
					t.Fatal("missing preflight fixture token")
				}
				return nil, failure
			}
			manifest := &inventory.Manifest{Profile: "dev", Services: map[string]inventory.ServiceConfig{"quartermaster": {Enabled: true, Host: "core"}}, Hosts: map[string]inventory.Host{"core": {Name: "core"}}}
			if gateway {
				manifest.Hosts["media"] = inventory.Host{Name: "media", Cluster: "media"}
				manifest.Clusters = map[string]inventory.ClusterConfig{"media": {Name: "Media"}}
				manifest.Services["livepeer-gateway"] = inventory.ServiceConfig{Enabled: true, Host: "media", Cluster: "media"}
			}
			rc := resolvedClusterWithEnv(manifest, map[string]string{"SERVICE_TOKEN": "fixture"})
			rc.Source = inventory.SourceContext
			rc.ContextSystemTenantID = "11111111-1111-4111-8111-111111111111"
			var warning bytes.Buffer
			rc.warningWriter = &warning
			data, runErr := rc.RuntimeData(t.Context(), "")
			if calls != 1 {
				t.Fatalf("runtime lookup not attempted: calls=%d", calls)
			}
			if gateway {
				if runErr == nil || !strings.Contains(runErr.Error(), "authoritative owner aliases are required for Livepeer gateway recovery rendering") || warning.Len() != 0 {
					t.Fatalf("gateway recovery error=%v warning=%s", runErr, warning.String())
				}
			} else if runErr != nil || data["system_tenant_id"] != rc.ContextSystemTenantID || !strings.Contains(warning.String(), "using the saved system tenant ID") {
				t.Fatalf("recovery failure=%v data=%v warning=%s", runErr, data, warning.String())
			}
		}
	}
}

func TestSavedSystemTenantDoesNotOverrideAuthoritativeFailure(t *testing.T) {
	original := releaseResolveSystemTenantIDFn
	t.Cleanup(func() { releaseResolveSystemTenantIDFn = original })
	for _, code := range []codes.Code{codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition} {
		releaseResolveSystemTenantIDFn = func(context.Context, *resolvedCluster) (string, error) {
			return "", status.Error(code, "alias unavailable authoritatively")
		}
		rc := resolvedClusterWithEnv(&inventory.Manifest{Services: map[string]inventory.ServiceConfig{}}, nil)
		rc.Source = inventory.SourceContext
		rc.ContextSystemTenantID = "11111111-1111-4111-8111-111111111111"
		var diagnostics bytes.Buffer
		rc.warningWriter = &diagnostics
		if _, err := rc.RuntimeData(t.Context(), ""); status.Code(err) != code {
			t.Fatalf("code %v reused saved identity: %v", code, err)
		}
		if diagnostics.Len() != 0 {
			t.Fatalf("authoritative failure warned about recovery: %s", diagnostics.String())
		}
	}
}
