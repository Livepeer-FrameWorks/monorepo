package grpc

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenants"
)

// stubOwnership swaps the package-level Quartermaster lookup functions so
// MintMistAdminSession sees canned ownership state without standing up a
// real Quartermaster gRPC server.
func stubOwnership(
	t *testing.T,
	nodeOwner *quartermasterpb.NodeOwnerResponse,
	nodeOwnerErr error,
	cluster *quartermasterpb.ClusterResponse,
	clusterErr error,
) {
	t.Helper()
	prevOwner, prevCluster := mistAdminGetNodeOwner, mistAdminGetCluster
	t.Cleanup(func() {
		mistAdminGetNodeOwner = prevOwner
		mistAdminGetCluster = prevCluster
	})
	mistAdminGetNodeOwner = func(s *CommodoreServer, ctx context.Context, nodeID string) (*quartermasterpb.NodeOwnerResponse, error) {
		return nodeOwner, nodeOwnerErr
	}
	mistAdminGetCluster = func(s *CommodoreServer, ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error) {
		return cluster, clusterErr
	}
}

// ctxAs builds a context carrying a trusted gateway-set identity. Tests
// MUST use this rather than context.Background() so the server's
// extractUserContext + ctxkeys.GetRole find what they expect.
func ctxAs(userID, tenantID, role string) context.Context {
	ctx := context.Background()
	if userID != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyUserID, userID)
	}
	if tenantID != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	}
	if role != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyRole, role)
	}
	return ctx
}

// mistAdminTestMaxMints bounds the audit-event transactions the test database
// accepts; no test mints more often with one server.
const mistAdminTestMaxMints = 4

func newMistAdminTestServer(t *testing.T) *CommodoreServer {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Every successful mint records its audit event in its own transaction.
	for range mistAdminTestMaxMints {
		mock.ExpectBegin()
		expectLegacyEventInsert(mock, eventMistAdminSessionMinted)
		mock.ExpectCommit()
	}
	// quartermasterClient stays nil because these tests replace the
	// ownership lookup functions.
	return &CommodoreServer{db: db, logger: logrus.New(), runtimeSettings: func() RuntimeSettings {
		return RuntimeSettings{JWTSecret: []byte("test-secret-please-do-not-use-in-prod")}
	}}
}

// A mint whose audit event cannot be recorded returns no token.
func TestMintMistAdminSession_AuditFailureWithholdsToken(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close() //nolint:errcheck
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO commodore\.service_event_outbox`).WillReturnError(errors.New("outbox unavailable"))
	mock.ExpectRollback()
	srv := &CommodoreServer{db: db, logger: logrus.New(), runtimeSettings: func() RuntimeSettings {
		return RuntimeSettings{JWTSecret: []byte("test-secret-please-do-not-use-in-prod")}
	}}
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	resp, err := srv.MintMistAdminSession(ctxAsOperator("platform-user", "tenant-ops", "owner"), &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if status.Code(err) != codes.Internal || resp.GetToken() != "" {
		t.Fatalf("mint with failed audit = (%v, %v), want Internal and no token", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func platformOfficialOwner(node, cluster string) *quartermasterpb.NodeOwnerResponse {
	return &quartermasterpb.NodeOwnerResponse{NodeId: node, ClusterId: cluster, ClusterName: cluster, NodeStatus: quartermasterpb.NodeStatusActive, ClusterIsActive: true}
}

func tenantOwnedOwner(node, cluster, ownerTenant string) *quartermasterpb.NodeOwnerResponse {
	t := ownerTenant
	return &quartermasterpb.NodeOwnerResponse{NodeId: node, ClusterId: cluster, ClusterName: cluster, OwnerTenantId: &t, NodeStatus: quartermasterpb.NodeStatusActive, ClusterIsActive: true}
}

func clusterResp(id string, isPlatformOfficial bool) *quartermasterpb.ClusterResponse {
	return &quartermasterpb.ClusterResponse{
		Cluster: &quartermasterpb.InfrastructureCluster{
			ClusterId:          id,
			IsPlatformOfficial: isPlatformOfficial,
		},
	}
}

// --- happy paths ---

// ctxAsOperator builds a trusted context carrying the platform_operator grant
// (as the gRPC interceptor sets it from the validated JWT's roles claim).
func ctxAsOperator(userID, tenantID, role string) context.Context {
	return context.WithValue(ctxAs(userID, tenantID, role), ctxkeys.KeyPlatformOperator, true)
}

func TestMintMistAdminSession_PlatformOperatorBreakGlassAllowed(t *testing.T) {
	srv := newMistAdminTestServer(t)
	for _, role := range []string{"owner", "admin", "member"} {
		t.Run(role, func(t *testing.T) {
			stubOwnership(t,
				platformOfficialOwner("edge-us-1", "media-us-1"), nil,
				clusterResp("media-us-1", true), nil,
			)
			// Break-glass is the platform_operator grant, not the tenant.
			ctx := ctxAsOperator("platform-user", "tenant-ops", role)
			resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
			if err != nil {
				t.Fatalf("mint: %v", err)
			}
			if resp.GetToken() == "" {
				t.Fatal("empty token")
			}

			// Token claims must come from the trusted context, not from
			// any request body field — round-trip through Validate.
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("GetMistAdminPrincipal").WithArgs("", "", "", "platform-user", "tenant-ops").WillReturnRows(sqlmock.NewRows(mistPrincipalColumns).AddRow(role, true, true, nil, true))
			validator := &CommodoreServer{db: db, logger: srv.logger, runtimeSettings: srv.runtimeSettings}
			vresp, err := validator.ValidateMistAdminSession(ctx, &commodorepb.ValidateMistAdminSessionRequest{
				Token:          resp.GetToken(),
				ExpectedNodeId: "edge-us-1",
			})
			if err != nil || !vresp.GetValid() {
				t.Fatalf("validate: valid=%v err=%v", vresp.GetValid(), err)
			}
			if vresp.GetUserId() != "platform-user" || vresp.GetTenantId() != "tenant-ops" || vresp.GetRole() != role {
				t.Errorf("token claims from request body, not trusted ctx: %+v", vresp)
			}
			if vresp.GetClusterId() != "media-us-1" {
				t.Errorf("cluster_id should be server-resolved; got %q", vresp.GetClusterId())
			}
		})
	}
}

func TestMintMistAdminSession_NonOperatorTenantDeniedOnPlatformOfficial(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	// Owner of some tenant, but no platform_operator grant: denied.
	ctx := ctxAs("u", tenants.SystemTenantID.String(), "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("non-operator on platform-official must be denied; got %v", err)
	}
}

func TestMintMistAdminSession_TenantPrivateAllowsOwnerTenant(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	ctx := ctxAs("acme-user", "tenant-acme", "owner")
	resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if resp.GetToken() == "" {
		t.Fatal("empty token")
	}
}

func TestMintMistAdminSession_TenantPrivateAllowsOwnerTenantAdmin(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	ctx := ctxAs("acme-admin", "tenant-acme", "admin")
	resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if resp.GetToken() == "" {
		t.Fatal("empty token")
	}
}

func TestMintMistAdminSession_RejectsReadScopedAPITokenBeforeOwnershipLookup(t *testing.T) {
	srv := newMistAdminTestServer(t)
	ctx := context.WithValue(ctxAs("acme-user", "tenant-acme", "owner"), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"infrastructure:read"})

	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("read-scoped token status = %v, want PermissionDenied", status.Code(err))
	}
}

func TestMintMistAdminSession_AllowsWriteScopedOwnerAPIToken(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	ctx := context.WithValue(ctxAs("acme-user", "tenant-acme", "owner"), ctxkeys.KeyAuthType, "api_token")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, []string{"infrastructure:write"})
	ctx = context.WithValue(ctx, ctxkeys.KeyAPITokenID, "token-1")

	resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if err != nil || resp.GetToken() == "" {
		t.Fatalf("write-scoped owner token mint: resp=%v err=%v", resp, err)
	}
}

// --- deny paths (the security-critical ones) ---

func TestMintMistAdminSession_DeniesMemberOnPlatformOfficial(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	ctx := ctxAs("member-user", "any-tenant", "member")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("member on platform-official must be denied; got %v", err)
	}
}

func TestMintMistAdminSession_DeniesTenantOwnerOnPlatformOfficial(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	ctx := ctxAs("u", "tenant-customer", "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("tenant owner on platform-owned node must be denied; got %v", err)
	}
}

func TestMintMistAdminSession_DeniesOwnerTenantMemberOnPrivateCluster(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	ctx := ctxAs("member-user", "tenant-acme", "member")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("owner tenant member must be denied; got %v", err)
	}
}

func TestMintMistAdminSession_PlatformOperatorCanAdminPrivateCluster(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	ctx := ctxAsOperator("platform-admin", "tenant-ops", "admin")
	resp, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if resp.GetToken() == "" {
		t.Fatal("empty token")
	}
}

func TestMintMistAdminSession_DeniesOtherTenantOnPrivateCluster(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil,
		clusterResp("acme-private", false), nil,
	)
	// Trusted identity says "tenant-evil" but the cluster is owned by
	// "tenant-acme" — must be PermissionDenied.
	ctx := ctxAs("evil-user", "tenant-evil", "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("cross-tenant access must be denied; got %v", err)
	}
}

func TestMintMistAdminSession_DeniesForeignTenantBeforeClusterLookup(t *testing.T) {
	srv := newMistAdminTestServer(t)
	previousOwner, previousCluster := mistAdminGetNodeOwner, mistAdminGetCluster
	t.Cleanup(func() {
		mistAdminGetNodeOwner = previousOwner
		mistAdminGetCluster = previousCluster
	})
	mistAdminGetNodeOwner = func(*CommodoreServer, context.Context, string) (*quartermasterpb.NodeOwnerResponse, error) {
		return tenantOwnedOwner("edge-acme-1", "acme-private", "tenant-acme"), nil
	}
	clusterCalls := 0
	mistAdminGetCluster = func(*CommodoreServer, context.Context, string) (*quartermasterpb.ClusterResponse, error) {
		clusterCalls++
		return nil, status.Error(codes.Unavailable, "quartermaster unavailable")
	}

	_, err := srv.MintMistAdminSession(ctxAs("foreign-owner", "tenant-foreign", "owner"), &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-acme-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("foreign tenant status = %v, want PermissionDenied", status.Code(err))
	}
	if clusterCalls != 0 {
		t.Fatalf("foreign tenant reached cluster lookup %d time(s)", clusterCalls)
	}
}

func TestMintMistAdminSession_DeniesPrivateClusterWithoutOwner(t *testing.T) {
	// Defensive: a tenant-private cluster row that somehow lacks
	// owner_tenant_id (data anomaly) must fail closed, not match-any.
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		&quartermasterpb.NodeOwnerResponse{NodeId: "edge-x", ClusterId: "weird"}, nil,
		clusterResp("weird", false), nil,
	)
	ctx := ctxAs("u", "any", "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-x"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("missing owner_tenant_id must fail closed; got %v", err)
	}
}

func TestMintMistAdminSession_RejectsMissingTrustedIdentity(t *testing.T) {
	srv := newMistAdminTestServer(t)
	// No user/tenant in context — extractUserContext should fail.
	_, err := srv.MintMistAdminSession(context.Background(), &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-x"})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("missing trusted identity must be Unauthenticated; got %v", err)
	}
}

func TestMintMistAdminSession_MasksUnclusteredNodeFromTenantCaller(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t, &quartermasterpb.NodeOwnerResponse{NodeId: "edge-unclustered"}, nil, nil, nil)

	_, err := srv.MintMistAdminSession(ctxAs("tenant-owner", "tenant-acme", "owner"), &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-unclustered"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unclustered node status = %v, want PermissionDenied", status.Code(err))
	}
}

func TestMintMistAdminSession_RejectsEmptyNode(t *testing.T) {
	srv := newMistAdminTestServer(t)
	ctx := ctxAs("u", tenants.SystemTenantID.String(), "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: ""})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty node_id must be InvalidArgument; got %v", err)
	}
}

func TestMintMistAdminSession_PropagatesNodeOwnerErrors(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t, nil, errors.New("qm boom"), nil, nil)
	ctx := ctxAs("u", tenants.SystemTenantID.String(), "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-x"})
	if status.Code(err) != codes.Internal {
		t.Errorf("quartermaster failure must be Internal; got %v", err)
	}
}

func TestMintMistAdminSession_HidesMissingNodeFromTenantCaller(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t, nil, status.Error(codes.NotFound, "Node not found"), nil, nil)
	ctx := ctxAs("u", tenants.SystemTenantID.String(), "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-missing"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("missing node must be hidden from tenant caller; got %v", err)
	}
}

func TestMintMistAdminSession_PreservesMissingNodeForPlatformOperator(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t, nil, status.Error(codes.NotFound, "Node not found"), nil, nil)
	ctx := ctxAsOperator("u", tenants.SystemTenantID.String(), "owner")
	_, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-missing"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("missing node must be NotFound for platform operator; got %v", err)
	}
}

// --- validate-side coverage ---

func TestValidateMistAdminSession_RejectsWrongNode(t *testing.T) {
	srv := newMistAdminTestServer(t)
	logs := &bytes.Buffer{}
	srv.logger = logging.NewLogger()
	srv.logger.SetOutput(logs)
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	ctx := ctxAsOperator("u", "tenant-ops", "owner")
	mint, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	resp, _ := srv.ValidateMistAdminSession(context.Background(), &commodorepb.ValidateMistAdminSessionRequest{
		Token:          mint.GetToken(),
		ExpectedNodeId: "edge-eu-1",
	})
	if resp.GetValid() {
		t.Error("token minted for edge-us-1 must not validate against edge-eu-1")
	}
	if got := logs.String(); !strings.Contains(got, "Mist admin session refused") || !strings.Contains(got, auth.ErrWrongMistAdminSessionNode.Error()) || strings.Contains(got, mint.GetToken()) {
		t.Errorf("the refusal log needs the reason and no token: %s", got)
	}
}

func TestValidateMistAdminSession_RejectsMissingExpectedNode(t *testing.T) {
	srv := newMistAdminTestServer(t)
	stubOwnership(t,
		platformOfficialOwner("edge-us-1", "media-us-1"), nil,
		clusterResp("media-us-1", true), nil,
	)
	ctx := ctxAsOperator("u", "tenant-ops", "owner")
	mint, err := srv.MintMistAdminSession(ctx, &commodorepb.MintMistAdminSessionRequest{NodeId: "edge-us-1"})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	resp, _ := srv.ValidateMistAdminSession(context.Background(), &commodorepb.ValidateMistAdminSessionRequest{
		Token:          mint.GetToken(),
		ExpectedNodeId: "", // caller bug — fail closed, not match-any
	})
	if resp.GetValid() {
		t.Error("empty expected_node_id must fail closed")
	}
}

func TestValidateMistAdminSession_RejectsEmptyToken(t *testing.T) {
	srv := newMistAdminTestServer(t)
	resp, err := srv.ValidateMistAdminSession(context.Background(), &commodorepb.ValidateMistAdminSessionRequest{
		Token:          "",
		ExpectedNodeId: "edge-us-1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetValid() {
		t.Error("empty token must be rejected")
	}
}
