package control

import (
	"context"

	"crypto/tls"
	"frameworks/api_balancing/internal/appconfig"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setMockValidator sets the package-level validateBootstrapTokenFn for tests
// and returns a cleanup function that restores it to nil.
func setMockValidator(t *testing.T, resp *quartermasterpb.ValidateBootstrapTokenResponse) {
	t.Helper()
	settings := *appconfig.Current()
	settings.AllowInsecure = true
	useFoghornConfig(t, &settings)
	validateBootstrapTokenFn = func(_ context.Context, _ string) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
		return resp, nil
	}
	t.Cleanup(func() { validateBootstrapTokenFn = nil })
}

// setUnregisteredNodes makes Quartermaster know no node.
func setUnregisteredNodes(t *testing.T) {
	t.Helper()
	previous := getNodeOwnerFn
	t.Cleanup(func() { getNodeOwnerFn = previous })
	getNodeOwnerFn = func(context.Context, string) (*quartermasterpb.NodeOwnerResponse, error) {
		return nil, status.Error(codes.NotFound, "Node not found")
	}
}

func TestPreRegisterEdge_ValidToken(t *testing.T) {
	t.Setenv("CLUSTER_ID", "us_west_1")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:     true,
		Kind:      "edge_node",
		ClusterId: "us_west_1",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_validtoken",
		ExternalIp:      "1.2.3.4",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.NodeId == "" {
		t.Fatal("expected non-empty node_id")
	}
	if len(resp.NodeId) != 12 {
		t.Errorf("expected 12-char hex node_id, got %q (len %d)", resp.NodeId, len(resp.NodeId))
	}

	if resp.ClusterSlug != "us-west-1" {
		t.Errorf("expected cluster_slug %q, got %q", "us-west-1", resp.ClusterSlug)
	}

	if resp.ClusterId != "us_west_1" {
		t.Errorf("expected cluster_id %q, got %q", "us_west_1", resp.ClusterId)
	}

	expectedEdge := "edge-" + resp.NodeId + ".us-west-1.example.com"
	if resp.EdgeDomain != expectedEdge {
		t.Errorf("expected edge_domain %q, got %q", expectedEdge, resp.EdgeDomain)
	}

	if resp.PoolDomain != "edge.us-west-1.example.com" {
		t.Errorf("expected pool_domain %q, got %q", "edge.us-west-1.example.com", resp.PoolDomain)
	}

	if resp.FoghornGrpcAddr != "foghorn.us-west-1.example.com:18029" {
		t.Errorf("expected foghorn_grpc_addr %q, got %q", "foghorn.us-west-1.example.com:18029", resp.FoghornGrpcAddr)
	}

	// Certs must NOT be returned from PreRegisterEdge (security: delivered via ConfigSeed only)
	if resp.GetCertPem() != "" { //nolint:staticcheck // intentionally testing deprecated field is empty
		t.Errorf("expected empty cert_pem, got %d bytes", len(resp.GetCertPem())) //nolint:staticcheck
	}
	if resp.GetKeyPem() != "" { //nolint:staticcheck // intentionally testing deprecated field is empty
		t.Errorf("expected empty key_pem, got %d bytes", len(resp.GetKeyPem())) //nolint:staticcheck
	}
	if len(resp.GetInternalCaBundle()) != 0 {
		t.Errorf("expected empty internal_ca_bundle by default, got %d bytes", len(resp.GetInternalCaBundle()))
	}
}

func TestPreRegisterEdge_ReturnsConfiguredCABundle(t *testing.T) {
	t.Setenv("CLUSTER_ID", "us_west_1")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})
	tmpDir := t.TempDir()
	caPath := filepath.Join(tmpDir, "ca.crt")
	want := "-----BEGIN CERTIFICATE-----\nTEST-CA\n-----END CERTIFICATE-----\n"
	if err := os.WriteFile(caPath, []byte(want), 0o600); err != nil {
		t.Fatalf("failed to write temp ca bundle: %v", err)
	}
	caSettings := &appconfig.Foghorn{PlatformRootDomain: "example.com"}
	caSettings.CAPath = caPath
	useFoghornConfig(t, caSettings)

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:     true,
		Kind:      "edge_node",
		ClusterId: "us_west_1",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_validtoken",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := string(resp.GetInternalCaBundle()); got != want {
		t.Fatalf("internal_ca_bundle = %q, want %q", got, want)
	}
}

func TestPreRegisterEdge_EmptyToken(t *testing.T) {
	srv := &EdgeProvisioningServer{}
	_, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "",
	})
	if err == nil {
		t.Fatal("expected error for empty token")
	}
	if !strings.Contains(err.Error(), "enrollment_token is required") {
		t.Errorf("expected enrollment_token error, got: %v", err)
	}
}

func TestPreRegisterEdge_WhitespaceOnlyToken(t *testing.T) {
	srv := &EdgeProvisioningServer{}
	_, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "   ",
	})
	if err == nil {
		t.Fatal("expected error for whitespace-only token")
	}
}

func TestPreRegisterEdge_InvalidToken(t *testing.T) {
	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:  false,
		Reason: "not_found",
	})

	srv := &EdgeProvisioningServer{}
	_, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_bogus",
	})
	if err == nil {
		t.Fatal("expected error for invalid token")
	}
	if !strings.Contains(err.Error(), "invalid enrollment token") {
		t.Errorf("expected 'invalid enrollment token' error, got: %v", err)
	}
}

func TestPreRegisterEdge_WrongTokenKind(t *testing.T) {
	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid: true,
		Kind:  "service",
	})

	srv := &EdgeProvisioningServer{}
	_, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_servicetoken",
	})
	if err == nil {
		t.Fatal("expected error for wrong token kind")
	}
	if !strings.Contains(err.Error(), "not valid for edge enrollment") {
		t.Errorf("expected 'not valid for edge enrollment' error, got: %v", err)
	}
}

func TestPreRegisterEdge_NoValidatorNoQM(t *testing.T) {
	// Both validateBootstrapTokenFn and quartermasterClient are nil
	validateBootstrapTokenFn = nil
	SetQuartermasterClient(nil)
	t.Cleanup(func() { validateBootstrapTokenFn = nil })

	srv := &EdgeProvisioningServer{}
	_, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_anytoken",
	})
	if err == nil {
		t.Fatal("expected error when QM client unavailable")
	}
	if !strings.Contains(err.Error(), "enrollment service unavailable") {
		t.Errorf("expected 'enrollment service unavailable' error, got: %v", err)
	}
}

func TestPreRegisterEdge_DefaultCluster(t *testing.T) {
	os.Unsetenv("CLUSTER_ID")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "frameworks.network"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid: true,
		Kind:  "edge_node",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_nobound",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.ClusterSlug != "default" {
		t.Errorf("expected cluster_slug %q, got %q", "default", resp.ClusterSlug)
	}
	if resp.ClusterId != "default" {
		t.Errorf("expected cluster_id %q, got %q", "default", resp.ClusterId)
	}

	if !strings.HasSuffix(resp.EdgeDomain, ".default.frameworks.network") {
		t.Errorf("expected edge_domain to end with .default.frameworks.network, got %q", resp.EdgeDomain)
	}
}

func TestPreRegisterEdge_TokenBoundCluster(t *testing.T) {
	t.Setenv("CLUSTER_ID", "env-cluster")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:     true,
		Kind:      "edge_node",
		ClusterId: "token-bound-cluster",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_bound",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.ClusterId != "token-bound-cluster" {
		t.Errorf("expected cluster_id %q, got %q", "token-bound-cluster", resp.ClusterId)
	}
}

func TestPreRegisterEdge_UniqueNodeIDs(t *testing.T) {
	t.Setenv("CLUSTER_ID", "test")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid: true,
		Kind:  "edge_node",
	})

	srv := &EdgeProvisioningServer{}
	seen := make(map[string]bool)
	for i := 0; i < 50; i++ {
		resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
			EnrollmentToken: "bt_unique",
		})
		if err != nil {
			t.Fatalf("iteration %d: unexpected error: %v", i, err)
		}
		if seen[resp.NodeId] {
			t.Fatalf("duplicate node_id %q on iteration %d", resp.NodeId, i)
		}
		seen[resp.NodeId] = true
	}
}

func TestPreRegisterEdge_UsesPreferredNodeIDWithoutDoublePrefix(t *testing.T) {
	setUnregisteredNodes(t)
	t.Setenv("CLUSTER_ID", "eu_west_1")
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:     true,
		Kind:      "edge_node",
		ClusterId: "eu_west_1",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_named",
		PreferredNodeId: "edge-eu-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.NodeId != "edge-eu-1" {
		t.Fatalf("expected preferred node_id to be preserved, got %q", resp.NodeId)
	}
	if resp.EdgeDomain != "edge-eu-1.eu-west-1.example.com" {
		t.Fatalf("expected non-double-prefixed edge_domain, got %q", resp.EdgeDomain)
	}
}

func TestPreRegisterEdge_EmptySanitizedClusterSlugFallsBackToDefault(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})

	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{
		Valid:     true,
		Kind:      "edge_node",
		ClusterId: "___",
	})

	srv := &EdgeProvisioningServer{}
	resp, err := srv.PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{EnrollmentToken: "bt_slug"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resp.ClusterSlug != "default" {
		t.Fatalf("expected default cluster slug, got %q", resp.ClusterSlug)
	}
	if !strings.Contains(resp.FoghornGrpcAddr, "foghorn.default.example.com:18029") {
		t.Fatalf("expected fallback foghorn addr with default slug, got %q", resp.FoghornGrpcAddr)
	}
}

func TestPreRegisterEdgeAdvertisesConfiguredExternalGRPCPort(t *testing.T) {
	t.Setenv("CLUSTER_ID", "us_west_1")
	cfg := &appconfig.Foghorn{PlatformRootDomain: "example.com"}
	cfg.ExternalGRPCBindAddr = ":18129"
	useFoghornConfig(t, cfg)
	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: "edge_node", ClusterId: "us_west_1"})

	resp, err := (&EdgeProvisioningServer{}).PreRegisterEdge(context.Background(), &foghornpb.PreRegisterEdgeRequest{
		EnrollmentToken: "bt_validtoken",
		ExternalIp:      "1.2.3.4",
	})
	if err != nil {
		t.Fatalf("PreRegisterEdge: %v", err)
	}
	if resp.FoghornGrpcAddr != "foghorn.us-west-1.example.com:18129" {
		t.Fatalf("foghorn_grpc_addr = %q, want the configured external listener port 18129", resp.FoghornGrpcAddr)
	}
}

func TestPreRegisterEdgeWaitsForPrivatePublicIdentity(t *testing.T) {
	setUnregisteredNodes(t)
	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: "edge_node", ClusterId: "new-private", TenantId: "owner"})
	useFoghornConfig(t, &appconfig.Foghorn{PlatformRootDomain: "example.com"})
	old := serverCert.certs.Load()
	t.Cleanup(func() { serverCert.certs.Store(old) })
	serverCert.certs.Store(nil)
	if err := serverCert.StoreBundles([]*ipcpb.TLSCertBundle{testTLSBundle(t, "cluster:media-us-1", "*.media-us-1.example.com")}); err != nil {
		t.Fatal(err)
	}
	srv := &EdgeProvisioningServer{}
	req := &foghornpb.PreRegisterEdgeRequest{EnrollmentToken: "bound-token", PreferredNodeId: "edge-fixed"}
	resp, err := srv.PreRegisterEdge(context.Background(), req)
	if resp != nil || status.Code(err) != codes.Unavailable {
		t.Fatalf("unready private identity advertised: resp=%v err=%v", resp, err)
	}
	pending := false
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Reason == "BOOTSTRAP_PUBLIC_IDENTITY_PENDING" {
			pending = true
		}
	}
	if !pending {
		t.Fatalf("pending identity not classified: %v", err)
	}
	bundle := testTLSBundle(t, "cluster:new-private", "*.new-private.example.com")
	if storeErr := serverCert.StoreBundles([]*ipcpb.TLSCertBundle{bundle}); storeErr != nil {
		t.Fatal(storeErr)
	}
	resp, err = srv.PreRegisterEdge(context.Background(), req)
	if err != nil || resp.GetClusterId() != "new-private" || resp.GetFoghornGrpcAddr() != "foghorn.new-private.example.com:18029" {
		t.Fatalf("ready private identity lost binding: resp=%v err=%v", resp, err)
	}
	if _, err := serverCert.GetCertificate(&tls.ClientHelloInfo{ServerName: "foghorn.new-private.example.com"}); err != nil {
		t.Fatal(err)
	}
}

func TestPreRegisterEdgeDoesNotClaimAnotherControlCellsCluster(t *testing.T) {
	old := localClusterID
	localClusterID = "cell-eu"
	t.Cleanup(func() { localClusterID = old })
	setMockValidator(t, &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: "edge_node", TenantId: "owner", ClusterId: "foreign-private-controller", BootstrapControlCellId: "cell-us"})
	response, err := (&EdgeProvisioningServer{}).PreRegisterEdge(t.Context(), &foghornpb.PreRegisterEdgeRequest{EnrollmentToken: "bound-token", PreferredNodeId: "fixed-node"})
	if response != nil || status.Code(err) != codes.Unavailable || isServedCluster("foreign-private-controller") {
		t.Fatalf("advisory call claimed a foreign controller's cluster: response=%v err=%v served=%v", response, err, isServedCluster("foreign-private-controller"))
	}
}
