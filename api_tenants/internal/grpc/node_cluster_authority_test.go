package grpc

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The mesh settings decide which nodes a cluster can take in, so its owner
// cannot change them.
func TestUpdateClusterMeshConfigRefusesClusterOwner(t *testing.T) {
	for _, role := range []string{"owner", "admin", "member"} {
		srv, _, mock := newMockQuartermasterServer(t)
		_, err := srv.UpdateClusterMeshConfig(tenantCtx("tenant-1", role), &quartermasterpb.UpdateClusterMeshConfigRequest{
			ClusterId: "edge-1", MeshCidr: "10.88.0.0/16", WgListenPort: 51820})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v, want PermissionDenied", role, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	}
}

func TestUpdateClusterMeshConfigAllowsService(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectExec(`UPDATE quartermaster\.infrastructure_clusters`).WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := srv.UpdateClusterMeshConfig(serviceCtx(), &quartermasterpb.UpdateClusterMeshConfigRequest{
		ClusterId: "edge-1", MeshCidr: "10.88.0.0/16", WgListenPort: 51820}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The write itself keeps a registered node in its cluster and an evicted or
// retired node out of service. The sanitized error still names the cluster the
// node is in, and a caller without control-plane authority never reaches it.
func TestCreateNodeRefusesMovedAndTerminalNodes(t *testing.T) {
	srv, _, unused := newMockQuartermasterServer(t)
	if _, err := srv.CreateNode(tenantCtx("tenant-1", "owner"), &quartermasterpb.CreateNodeRequest{
		NodeId: "node-1", ClusterId: "cluster-1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant CreateNode = %v, want PermissionDenied", err)
	}
	if err := unused.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, cluster, status, message string
	}{
		{"another cluster", "cluster-2", "active", "already exists in cluster cluster-2"},
		{"evicted", "cluster-1", "evicted", "in cluster cluster-1 is evicted or retired"},
		{"retired in another cluster", "cluster-2", "retired", "in cluster cluster-2 is evicted or retired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT EXISTS`).WithArgs("cluster-1").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			mock.ExpectBegin()
			expectSuspension(mock, false)
			expectEnrollmentPause(mock, false)
			mock.ExpectQuery(lockNodeMachineIdentityQuery).WithArgs("node-1").
				WillReturnRows(sqlmock.NewRows(nodeMachineIdentityColumns).
					AddRow(tc.cluster, tc.status, "other-name", "edge", nil, nil, "10.88.0.7", "key-1", int32(51820)))
			mock.ExpectExec(`(?s)INSERT INTO quartermaster\.infrastructure_nodes.*ON CONFLICT \(node_id\) DO UPDATE SET.*` +
				`WHERE quartermaster\.infrastructure_nodes\.cluster_id = EXCLUDED\.cluster_id\s+` +
				`AND COALESCE\(quartermaster\.infrastructure_nodes\.status, ''\) NOT IN \('retired', 'evicted'\)`).
				WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectCommit()
			mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).WithArgs("node-1").
				WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "status"}).AddRow(tc.cluster, tc.status))
			_, err := srv.CreateNode(serviceCtx(), &quartermasterpb.CreateNodeRequest{
				NodeId: "node-1", ClusterId: "cluster-1", NodeName: "node", NodeType: "edge"})
			err = grpcutil.SanitizeError(err)
			if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), tc.message) {
				t.Fatalf("CreateNode = %v, want FailedPrecondition saying %q", err, tc.message)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An owner-level access row is not ownership.
func TestCreateEnrollmentTokenNeedsClusterOwnership(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`^SELECT EXISTS \( SELECT 1 FROM quartermaster\.infrastructure_clusters WHERE cluster_id = \$1 AND owner_tenant_id = \$2 AND is_active = true \)$`).
		WithArgs("cluster-1", "tenant-former-owner").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	_, err := srv.CreateEnrollmentToken(tenantCtx("tenant-former-owner", "owner"), &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: "cluster-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("CreateEnrollmentToken = %v, want PermissionDenied", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Release targets and node status are owner actions too, so an owner-level
// access row does not allow them either.
func TestOwnerActionsNeedClusterOwnership(t *testing.T) {
	const tenant = "tenant-former-owner"
	t.Run("release target", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectQuery(`^SELECT EXISTS \( SELECT 1 FROM quartermaster\.infrastructure_clusters WHERE cluster_id = \$1 AND owner_tenant_id = \$2 AND is_active = true \)$`).
			WithArgs("cluster-1", tenant).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		_, err := srv.authorizeClusterReleaseTarget(tenantCtx(tenant, "owner"), "cluster-1", authz.ActionManageEdgeCluster)
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("release target = %v, want PermissionDenied", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("node status", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`WHERE \(n\.node_id = \$1 OR n\.id::text = \$1\) AND c\.owner_tenant_id = \$2::uuid FOR SHARE OF c$`).
			WithArgs("edge-1", tenant).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`n\.cluster_id IN \( SELECT c\.cluster_id FROM quartermaster\.infrastructure_clusters c WHERE c\.owner_tenant_id = \$3 AND c\.is_active = true \) AND \(COALESCE\(n\.status, ''\) NOT IN \('retired', 'evicted'\) OR n\.status = \$2\) RETURNING`).
			WithArgs("edge-1", "retired", tenant).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		mock.ExpectQuery(`SELECT EXISTS`).WithArgs("edge-1", tenant).WillReturnRows(sqlmock.NewRows([]string{"terminal"}).AddRow(false))
		_, err := srv.UpdateNodeStatus(tenantCtx(tenant, "owner"), &quartermasterpb.UpdateNodeStatusRequest{NodeId: "edge-1", Status: "retired"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("node status = %v, want NotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// A cluster transferred after the owner check is left as it is, and the former
// owner learns that ownership changed but not who the new owner is.
func TestOwnerWritesRefuseAfterTransfer(t *testing.T) {
	const owner, next, guest = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	const lockOwner = `SELECT COALESCE\(owner_tenant_id = \$2::uuid, FALSE\) FROM quartermaster\.infrastructure_clusters WHERE cluster_id = \$1 FOR SHARE`
	ctx := tenantCtx(owner, "owner")
	ownerRow := func(id string) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"owner_tenant_id"}).AddRow(id)
	}
	lockRefused := func(mock sqlmock.Sqlmock) {
		mock.ExpectBegin()
		mock.ExpectQuery(lockOwner).WithArgs("cluster-1", owner).WillReturnRows(sqlmock.NewRows([]string{"owned"}).AddRow(false))
		mock.ExpectRollback()
	}
	updateCluster := func(req *quartermasterpb.UpdateClusterRequest) func(*QuartermasterServer) error {
		return func(s *QuartermasterServer) error {
			req.ClusterId = "cluster-1"
			_, err := s.UpdateCluster(ctx, req)
			return err
		}
	}
	guardedUpdate := func(set, rest string) func(sqlmock.Sqlmock) {
		return func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT owner_tenant_id`).WillReturnRows(ownerRow(owner))
			mock.ExpectBegin()
			mock.ExpectExec(`SET `+set+` = \$1, updated_at = NOW\(\) WHERE cluster_id = \$2 AND owner_tenant_id = \$3::uuid`+rest+`$`).
				WithArgs(sqlmock.AnyArg(), "cluster-1", owner).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`SELECT owner_tenant_id`).WillReturnRows(ownerRow(next))
			mock.ExpectRollback()
		}
	}
	name, visibility := "renamed", quartermasterpb.ClusterVisibility_CLUSTER_VISIBILITY_PRIVATE
	on, off := true, false
	for _, tc := range []struct {
		name   string
		expect func(sqlmock.Sqlmock)
		call   func(*QuartermasterServer) error
	}{
		{"cluster name", guardedUpdate("cluster_name", ""), updateCluster(&quartermasterpb.UpdateClusterRequest{ClusterName: &name})},
		{"private sources on", guardedUpdate("allow_private_pull_sources", ` AND cluster_class IN .*`),
			updateCluster(&quartermasterpb.UpdateClusterRequest{AllowPrivatePullSources: &on})},
		{"private sources off", guardedUpdate("allow_private_pull_sources", ""),
			updateCluster(&quartermasterpb.UpdateClusterRequest{AllowPrivatePullSources: &off})},
		{"marketplace", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT c\.owner_tenant_id`).WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id", "is_provider"}).AddRow(owner, false))
			mock.ExpectBegin()
			mock.ExpectExec(`WHERE cluster_id = \$3 AND owner_tenant_id = \$4::uuid$`).
				WithArgs("private", "tenant_private", "cluster-1", owner).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectRollback()
		}, func(s *QuartermasterServer) error {
			_, err := s.UpdateClusterMarketplace(ctx, &quartermasterpb.UpdateClusterMarketplaceRequest{ClusterId: "cluster-1", Visibility: &visibility})
			return err
		}},
		{"release target", func(mock sqlmock.Sqlmock) {
			exists := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"exists"}).AddRow(true) }
			mock.ExpectQuery(`SELECT EXISTS.*owner_tenant_id = \$2`).WithArgs("cluster-1", owner).WillReturnRows(exists())
			mock.ExpectQuery(`SELECT EXISTS.*edge_releases`).WillReturnRows(exists())
			lockRefused(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.SetClusterReleaseTarget(ctx, &quartermasterpb.SetClusterReleaseTargetRequest{
				Target: &quartermasterpb.ClusterReleaseTarget{ClusterId: "cluster-1", Channel: "stable", TargetVersion: "v1.2.3"}})
			return err
		}},
		{"invite creation", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT owner_tenant_id, cluster_name`).
				WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id", "cluster_name", "cluster_class", "is_platform_official", "visibility"}).
					AddRow(owner, "cluster", "tenant_private", false, "private"))
			mock.ExpectQuery(`SELECT name FROM quartermaster\.tenants`).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("guest"))
			mock.ExpectQuery(`SELECT id FROM quartermaster\.cluster_invites`).WillReturnError(sql.ErrNoRows)
			lockRefused(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateClusterInvite(ctx, &quartermasterpb.CreateClusterInviteRequest{
				ClusterId: "cluster-1", OwnerTenantId: owner, InvitedTenantId: guest})
			return err
		}},
		{"invite revocation", func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT i\.cluster_id, c\.owner_tenant_id`).
				WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "owner_tenant_id"}).AddRow("cluster-1", owner))
			lockRefused(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.RevokeClusterInvite(ctx, &quartermasterpb.RevokeClusterInviteRequest{InviteId: guest, OwnerTenantId: owner})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			tc.expect(mock)
			err := grpcutil.SanitizeError(tc.call(srv))
			if message := status.Convert(err).Message(); status.Code(err) != codes.FailedPrecondition ||
				!strings.Contains(message, "ownership changed") || strings.Contains(message, next) {
				t.Errorf("%v, want FailedPrecondition saying only that ownership changed", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
	for name, call := range map[string]func(*QuartermasterServer) error{
		"approval": func(s *QuartermasterServer) error {
			_, err := s.ApproveClusterSubscription(ctx, &quartermasterpb.ApproveClusterSubscriptionRequest{SubscriptionId: guest, OwnerTenantId: owner})
			return err
		},
		"rejection": func(s *QuartermasterServer) error {
			_, err := s.RejectClusterSubscription(ctx, &quartermasterpb.RejectClusterSubscriptionRequest{SubscriptionId: guest, OwnerTenantId: owner})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectBegin()
			mock.ExpectQuery(`FOR UPDATE OF a FOR SHARE OF c$`).WillReturnError(sql.ErrNoRows)
			mock.ExpectRollback()
			if err := call(srv); status.Code(err) != codes.PermissionDenied {
				t.Errorf("%v, want PermissionDenied", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Without a named cluster, service registration considers platform clusters
// only, so a customer's cluster is refused even as the only active one.
func TestBootstrapServiceFallbackConsidersPlatformClustersOnly(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`(?s)FROM quartermaster\.infrastructure_clusters\s+WHERE is_active = true\s+` +
		`AND COALESCE\(cluster_class, ''\) NOT IN \('tenant_private', 'third_party_marketplace'\)\s+` +
		`AND COALESCE\(deployment_model, ''\) <> 'self-hosted'\s+AND \(.*owner_tenant_id IS NULL.*alias = 'frameworks'`).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id"}))
	_, err := srv.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{Type: "bridge", Port: 9000, Host: "10.0.0.2"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("BootstrapService = %v, want Unavailable", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A tenant-issued token stops working once its tenant no longer owns the
// cluster, both when it is validated and when it is used.
func TestTenantIssuedEdgeTokenNeedsCurrentOwner(t *testing.T) {
	const ownerQuery = `(?s)FROM quartermaster\.bootstrap_tokens token.*token\.created_by IS NOT NULL.*owner_tenant_id IS DISTINCT FROM token\.tenant_id`
	t.Run("validate", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectQuery(`SELECT kind, tenant_id, cluster_id`).WithArgs(hashBootstrapToken("bt_edge")).
			WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
				AddRow("edge_node", "tenant-1", "cluster-1", nil, time.Now().Add(time.Hour), nil, int32(0), nil, []byte(`{}`)))
		mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM quartermaster\.infrastructure_clusters`).WithArgs("cluster-1", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"cluster_active", "tenant_active"}).AddRow(true, true))
		mock.ExpectQuery(ownerQuery).WithArgs(hashBootstrapToken("bt_edge")).WillReturnRows(sqlmock.NewRows([]string{"lost"}).AddRow(true))
		resp, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "bt_edge", Consume: true})
		if err != nil || resp.GetValid() || resp.GetReason() != "cluster_owner_changed" {
			t.Fatalf("validation = %v, %v", resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("enroll", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens\s+WHERE token_hash = \$1 AND kind = 'edge_node'`).
			WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("token-id", "tenant-1", "cluster-1", nil, int32(0), time.Now().Add(time.Hour), nil))
		mock.ExpectQuery(`FROM quartermaster\.infrastructure_clusters\s+WHERE cluster_id = \$1\s+FOR SHARE`).
			WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
		mock.ExpectQuery(`FROM quartermaster\.tenants\s+WHERE id = \$1::uuid\s+FOR SHARE`).
			WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
		mock.ExpectQuery(ownerQuery).WithArgs(hashBootstrapToken("bt_edge")).WillReturnRows(sqlmock.NewRows([]string{"lost"}).AddRow(true))
		mock.ExpectRollback()
		_, err := srv.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{Token: "bt_edge", Hostname: "edge-1"})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("BootstrapEdgeNode = %v, want PermissionDenied", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// No path that can set an invite's access level accepts owner, however it is
// written, including one already stored.
func TestPrivateInvitesNeverGrantOwner(t *testing.T) {
	const owner, invited = "tenant-owner", "tenant-invited"
	for _, level := range []string{"owner", " Owner "} {
		t.Run("create "+level, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			_, err := srv.CreateClusterInvite(tenantCtx(owner, "owner"), &quartermasterpb.CreateClusterInviteRequest{
				ClusterId: "cluster-1", OwnerTenantId: owner, InvitedTenantId: invited, AccessLevel: level})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("CreateClusterInvite = %v, want InvalidArgument", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("accept "+level, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`FROM quartermaster\.cluster_invites i\s+JOIN`).WillReturnRows(sqlmock.NewRows([]string{"id", "cluster_id", "invited_tenant_id",
				"access_level", "resource_limits", "pricing_model", "owner_tenant_id", "cluster_class", "is_platform_official", "visibility"}).
				AddRow("invite-1", "cluster-1", invited, level, []byte("{}"), "free_unmetered", owner, "tenant_private", false, "private"))
			_, err := srv.AcceptClusterInvite(tenantCtx(invited, "owner"), &quartermasterpb.AcceptClusterInviteRequest{TenantId: invited, InviteToken: "invite"})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("AcceptClusterInvite = %v, want FailedPrecondition", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("request "+level, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT visibility, pricing_model`).WillReturnRows(sqlmock.NewRows([]string{"visibility", "pricing_model",
				"requires_approval", "owner_tenant_id", "cluster_class", "is_platform_official"}).
				AddRow("private", "free_unmetered", false, sql.NullString{String: owner, Valid: true}, "tenant_private", false))
			mock.ExpectQuery(`SELECT id, cluster_id, invited_tenant_id, access_level, resource_limits`).WillReturnRows(sqlmock.NewRows([]string{
				"id", "cluster_id", "invited_tenant_id", "access_level", "resource_limits"}).AddRow("invite-1", "cluster-1", invited, level, []byte("{}")))
			_, err := srv.RequestClusterSubscription(tenantCtx(invited, "owner"), &quartermasterpb.RequestClusterSubscriptionRequest{
				TenantId: invited, ClusterId: "cluster-1", InviteToken: ptr("invite")})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("RequestClusterSubscription = %v, want FailedPrecondition", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
