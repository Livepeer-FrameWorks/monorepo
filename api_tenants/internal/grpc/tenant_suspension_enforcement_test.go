package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	suspendedOwner  = "11111111-1111-4111-8111-111111111111"
	suspendedMember = "22222222-2222-4222-8222-222222222222"
	// lockSuspensionQuery names the tenants of an operation and the owners of
	// its clusters, and holds their state for the transaction.
	lockSuspensionQuery = `(?s)SELECT t\.operator_suspended_at IS NOT NULL\s+FROM quartermaster\.tenants t.*owner_tenant_id.*FOR SHARE OF t`
)

func expectSuspension(mock sqlmock.Sqlmock, suspended ...bool) {
	rows := sqlmock.NewRows([]string{"suspended"})
	for _, state := range suspended {
		rows.AddRow(state)
	}
	mock.ExpectQuery(lockSuspensionQuery).WillReturnRows(rows)
}

// Each operation is refused in its own transaction, before it writes, when the
// tenant it acts for or the owner of its cluster is suspended.
func TestSuspendedTenantIsRefused(t *testing.T) {
	ptr := func(s string) *string { return &s }
	expires := time.Now().Add(time.Hour)
	exists := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT EXISTS`).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	}
	clusterLock := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`FROM quartermaster\.infrastructure_clusters\s+WHERE cluster_id = \$1\s+FOR SHARE`).
			WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
	}
	infraToken := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`kind = 'infrastructure_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip", "metadata"}).
			AddRow("token-id", suspendedMember, "cluster-1", nil, int32(0), expires, nil, "{}"))
	}
	type operation struct {
		name   string
		code   codes.Code
		expect func(sqlmock.Sqlmock)
		call   func(*QuartermasterServer) error
	}
	operations := []operation{
		{"edge enrollment", codes.PermissionDenied, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`kind = 'edge_node'`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("token-id", suspendedMember, "cluster-1", nil, int32(0), expires, nil))
			expectEnrollmentLocks(mock, "cluster-1", suspendedMember)
		}, func(s *QuartermasterServer) error {
			_, err := s.BootstrapEdgeNode(context.Background(), &quartermasterpb.BootstrapEdgeNodeRequest{Token: "t", Hostname: "edge-1"})
			return err
		}},
		{"infrastructure enrollment", codes.PermissionDenied, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			infraToken(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.BootstrapInfrastructureNode(context.Background(), &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "edge", WireguardPublicKey: ptr("key")})
			return err
		}},
		{"infrastructure enrollment replay", codes.PermissionDenied, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens WHERE token_hash = \$1 AND kind = 'infrastructure_node'`).
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "cluster_id", "expires_at", "expected_ip"}).AddRow(suspendedMember, "cluster-1", expires, nil))
			mock.ExpectQuery(`JOIN quartermaster\.infrastructure_clusters c ON c\.cluster_id = n\.cluster_id\s+WHERE n\.node_id = \$1`).
				WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "public_key", "wireguard_ip", "port", "tenant_id", "status"}).AddRow("cluster-1", "key", "10.0.0.2", int32(51820), suspendedOwner, "active"))
		}, func(s *QuartermasterServer) error {
			_, err := s.BootstrapInfrastructureNode(context.Background(), &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "edge", NodeId: ptr("node-1"), WireguardPublicKey: ptr("key")})
			return err
		}},
		{"service registration with a token", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`SELECT kind, COALESCE\(cluster_id, ''\), expires_at`).
				WillReturnRows(sqlmock.NewRows([]string{"kind", "cluster_id", "expires_at", "tenant_id"}).AddRow("service", "cluster-1", expires, suspendedMember))
		}, func(s *QuartermasterServer) error {
			_, err := s.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{Type: "bridge", Token: ptr("t"), Port: 18000, Host: "10.0.0.1"})
			return err
		}},
		{"node creation", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			exists(mock)
			mock.ExpectBegin()
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateNode(serviceCtx(), &quartermasterpb.CreateNodeRequest{NodeId: "node-1", ClusterId: "cluster-1"})
			return err
		}},
		{"enrollment token issue", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			exists(mock)
			mock.ExpectBegin()
			clusterLock(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateEnrollmentToken(serviceCtx(), &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: "cluster-1", TenantId: ptr(suspendedMember)})
			return err
		}},
		{"bootstrap token issue", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateBootstrapToken(serviceCtx(), &quartermasterpb.CreateBootstrapTokenRequest{Name: "n", Kind: "edge_node", TenantId: ptr(suspendedMember), ClusterId: ptr("cluster-1")})
			return err
		}},
		{"cluster creation", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			exists(mock)
			mock.ExpectBegin()
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateCluster(serviceCtx(), &quartermasterpb.CreateClusterRequest{ClusterId: "cluster-1", ClusterType: "edge", OwnerTenantId: ptr(suspendedOwner)})
			return err
		}},
		{"ownership change", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT owner_tenant_id`).WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id"}).AddRow(suspendedMember))
			exists(mock)
			mock.ExpectBegin()
			mock.ExpectExec(`UPDATE quartermaster\.infrastructure_clusters`).WillReturnResult(sqlmock.NewResult(0, 1))
		}, func(s *QuartermasterServer) error {
			_, err := s.UpdateCluster(serviceCtx(), &quartermasterpb.UpdateClusterRequest{ClusterId: "cluster-1", OwnerTenantId: ptr(suspendedOwner)})
			return err
		}},
		{"invite creation", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT owner_tenant_id, cluster_name`).
				WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id", "cluster_name", "cluster_class", "is_platform_official", "visibility"}).
					AddRow(suspendedOwner, "cluster", "tenant_private", false, "private"))
			mock.ExpectQuery(`SELECT name FROM quartermaster\.tenants`).WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("guest"))
			mock.ExpectQuery(`SELECT id FROM quartermaster\.cluster_invites`).WillReturnError(sql.ErrNoRows)
			mock.ExpectBegin()
			clusterLock(mock)
		}, func(s *QuartermasterServer) error {
			_, err := s.CreateClusterInvite(serviceCtx(), &quartermasterpb.CreateClusterInviteRequest{ClusterId: "cluster-1", OwnerTenantId: suspendedOwner, InvitedTenantId: suspendedMember})
			return err
		}},
		{"invite acceptance", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`FROM quartermaster\.cluster_invites i\s+JOIN`).WillReturnRows(sqlmock.NewRows([]string{"id", "cluster_id", "invited_tenant_id",
				"access_level", "resource_limits", "pricing_model", "owner_tenant_id", "cluster_class", "is_platform_official", "visibility"}).
				AddRow("invite-1", "cluster-1", suspendedMember, "subscriber", []byte("{}"), "free_unmetered", suspendedOwner, "tenant_private", false, "private"))
			mock.ExpectBegin()
		}, func(s *QuartermasterServer) error {
			_, err := s.AcceptClusterInvite(serviceCtx(), &quartermasterpb.AcceptClusterInviteRequest{TenantId: suspendedMember, InviteToken: "invite"})
			return err
		}},
		{"subscription request", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`SELECT visibility, pricing_model`).WillReturnRows(sqlmock.NewRows([]string{"visibility", "pricing_model",
				"requires_approval", "owner_tenant_id", "cluster_class", "is_platform_official"}).AddRow("private", "free_unmetered", false, suspendedOwner, "tenant_private", false))
			mock.ExpectQuery(`SELECT id, cluster_id, invited_tenant_id, access_level, resource_limits`).WillReturnRows(sqlmock.NewRows([]string{
				"id", "cluster_id", "invited_tenant_id", "access_level", "resource_limits"}).AddRow("invite-1", "cluster-1", suspendedMember, "subscriber", []byte("{}")))
			mock.ExpectBegin()
		}, func(s *QuartermasterServer) error {
			_, err := s.RequestClusterSubscription(serviceCtx(), &quartermasterpb.RequestClusterSubscriptionRequest{TenantId: suspendedMember, ClusterId: "cluster-1", InviteToken: ptr("invite")})
			return err
		}},
		{"subscription approval", codes.FailedPrecondition, func(mock sqlmock.Sqlmock) {
			mock.ExpectBegin()
			mock.ExpectQuery(`(?s)FOR UPDATE OF a\s+FOR SHARE OF c`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "cluster_id", "access_source",
				"subscription_status", "owner_tenant_id", "pricing_model", "is_platform_official"}).AddRow(suspendedMember, "cluster-1", "marketplace_subscription", "pending_approval", suspendedOwner, "metered", false))
		}, func(s *QuartermasterServer) error {
			_, err := s.ApproveClusterSubscription(serviceCtx(), &quartermasterpb.ApproveClusterSubscriptionRequest{SubscriptionId: suspendedMember, OwnerTenantId: suspendedOwner})
			return err
		}},
	}
	for _, op := range operations {
		for _, state := range []struct {
			name   string
			expect func(sqlmock.Sqlmock)
			code   codes.Code
		}{
			{"suspended", func(mock sqlmock.Sqlmock) { expectSuspension(mock, false, true) }, op.code},
			{"unreadable", func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(lockSuspensionQuery).WillReturnError(errors.New("read failed"))
			}, codes.Internal},
		} {
			t.Run(op.name+"/"+state.name, func(t *testing.T) {
				srv, _, mock := newMockQuartermasterServer(t)
				op.expect(mock)
				state.expect(mock)
				mock.ExpectRollback()
				if err := op.call(srv); status.Code(err) != state.code {
					t.Errorf("%v, want %v", err, state.code)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

func TestSuspendedOwnerCannotCreatePrivateCluster(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`RETURNING max_owned_clusters, is_provider`).
		WillReturnRows(sqlmock.NewRows([]string{"max_owned_clusters", "is_provider", "suspended"}).AddRow(1, false, true))
	mock.ExpectRollback()
	err := srv.createOwnedPrivateCluster(context.Background(), ownedPrivateClusterCreate{tenantID: suspendedOwner, clusterID: "cluster-1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("create = %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestBootstrapServiceWithoutTokenRefusesSuspendedOwner(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	cluster := "cluster-1"
	mock.ExpectQuery(`SELECT is_active`).WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
	expectSuspension(mock, true)
	_, err := srv.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{Type: "bridge", ClusterId: &cluster, Port: 18000, Host: "10.0.0.1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("register = %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

// Every token kind is refused, whether it is only checked or also spent.
func TestValidateBootstrapTokenRefusesSuspendedTenant(t *testing.T) {
	for _, kind := range []string{"edge_node", "service", "infrastructure_node"} {
		for _, consume := range []bool{false, true} {
			t.Run(kind, func(t *testing.T) {
				srv, _, mock := newMockQuartermasterServer(t)
				mock.ExpectQuery(`SELECT kind, tenant_id, cluster_id`).
					WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
						AddRow(kind, "tenant-1", "cluster-1", nil, time.Now().Add(time.Hour), nil, int32(0), nil, []byte(`{}`)))
				if kind == "edge_node" {
					expectEdgeTokenScope(mock, "cluster-1", true, true)
				}
				if consume {
					mock.ExpectBegin()
					mock.ExpectExec(`UPDATE quartermaster\.bootstrap_tokens`).WillReturnResult(sqlmock.NewResult(0, 1))
				}
				expectSuspension(mock, true)
				if consume {
					mock.ExpectRollback()
				}
				resp, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "bt", Consume: consume})
				if err != nil || resp.GetValid() || resp.GetReason() != "tenant_suspended" {
					t.Errorf("validation = %v, %v, want tenant_suspended", resp, err)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// A machine ID or MAC match ends the lookup. An address may belong to another
// server by now, so a suspended tenant's node is skipped there.
func TestResolveNodeFingerprintRefusesSuspendedTenant(t *testing.T) {
	machine, macs := "machine", "macs"
	for name, req := range map[string]*quartermasterpb.ResolveNodeFingerprintRequest{
		"machine ID": {PeerIp: "203.0.113.10", MachineIdSha256: &machine},
		"MACs":       {PeerIp: "203.0.113.10", MacsSha256: &macs},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`(?s)operator_suspended_at IS NOT NULL.*FROM quartermaster\.node_fingerprints nf`).
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "node_id", "public_key", "status", "cluster_active", "suspended"}).
					AddRow("tenant-1", "node-1", testNodeIdentityPublicKey(), "active", true, true))
			_, err := srv.ResolveNodeFingerprint(serviceCtx(), req)
			if status.Code(err) != codes.PermissionDenied {
				t.Errorf("resolve = %v, want PermissionDenied", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
	t.Run("address", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectQuery(`(?s)WHERE \$1::inet = ANY\(nf\.seen_ips\).*owner\.operator_suspended_at IS NULL.*tenant\.operator_suspended_at IS NULL`).WillReturnError(sql.ErrNoRows)
		_, err := srv.ResolveNodeFingerprint(serviceCtx(), &quartermasterpb.ResolveNodeFingerprintRequest{PeerIp: "203.0.113.10"})
		if status.Code(err) != codes.NotFound {
			t.Errorf("resolve = %v, want NotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
	})
}

func TestValidateTenantReportsOperatorSuspension(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`(?s)operator_suspended_at IS NOT NULL.*FROM quartermaster\.tenants`).
		WillReturnRows(sqlmock.NewRows([]string{"name", "is_active", "rate_limit_per_minute", "rate_limit_burst", "operator_suspended"}).AddRow("Tenant", true, 60, 120, true))
	resp, err := srv.ValidateTenant(serviceCtx(), &quartermasterpb.ValidateTenantRequest{TenantId: suspendedMember})
	if err != nil || resp.GetValid() || resp.GetIsActive() || !resp.GetOperatorSuspended() || resp.GetIsSuspended() {
		t.Fatalf("validation = %v, %v", resp, err)
	}
}

func TestSetTenantOperatorSuspension(t *testing.T) {
	for _, test := range []struct {
		name            string
		suspended       bool
		stored          bool
		storedRevision  int64
		revision        int64
		applied, result bool
	}{
		{"suspension", true, false, 0, 1, true, true},
		{"unsuspension revokes what was issued meanwhile", false, true, 1, 2, true, false},
		{"suspension that arrives after its unsuspension", true, false, 2, 1, false, false},
		{"unsuspension that arrives after a newer suspension", false, true, 3, 2, false, true},
		{"repeated delivery", true, true, 1, 1, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectBegin()
			mock.ExpectQuery(`(?s)FROM quartermaster\.bootstrap_tokens.*ORDER BY token\.id\s+FOR UPDATE OF token`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("token-id"))
			mock.ExpectQuery(`(?s)operator_suspension_revision\s+FROM quartermaster\.tenants.*FOR UPDATE`).WithArgs(suspendedMember).
				WillReturnRows(sqlmock.NewRows([]string{"suspended", "revision"}).AddRow(test.stored, test.storedRevision))
			if test.applied {
				mock.ExpectExec(`(?s)UPDATE quartermaster\.tenants\s+SET operator_suspended_at`).
					WithArgs(test.suspended, test.revision, suspendedMember).WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectExec(`(?s)UPDATE quartermaster\.bootstrap_tokens token\s+SET expires_at = NOW\(\)`).WithArgs(suspendedMember).
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectQuery(`(?s)UPDATE quartermaster\.cluster_invites invite\s+SET status = 'revoked'`).WithArgs(suspendedMember).
					WillReturnRows(sqlmock.NewRows([]string{"id", "cluster_id", "owner_tenant_id"}).AddRow("33333333-3333-4333-8333-333333333333", "cluster-1", suspendedOwner))
				expectServiceEventOutbox(mock, "cluster_invite_revoked", suspendedOwner)
				expectServiceEventOutbox(mock, "tenant_updated", suspendedMember)
			}
			mock.ExpectCommit()
			resp, err := srv.SetTenantOperatorSuspension(serviceCtx(), &quartermasterpb.SetTenantOperatorSuspensionRequest{
				TenantId: suspendedMember, Suspended: test.suspended, Revision: test.revision})
			wantRevision := max(test.revision, test.storedRevision)
			if err != nil || resp.GetApplied() != test.applied || resp.GetSuspended() != test.result || resp.GetRevision() != wantRevision {
				t.Errorf("response = %v, %v", resp, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
	t.Run("needs a service token", func(t *testing.T) {
		srv, _, _ := newMockQuartermasterServer(t)
		_, err := srv.SetTenantOperatorSuspension(tenantCtx(suspendedMember, "owner"), &quartermasterpb.SetTenantOperatorSuspensionRequest{TenantId: suspendedMember, Revision: 1})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("tenant call = %v, want PermissionDenied", err)
		}
	})
	t.Run("unknown tenant", func(t *testing.T) {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`FROM quartermaster\.tenants`).WillReturnError(sql.ErrNoRows)
		mock.ExpectRollback()
		_, err := srv.SetTenantOperatorSuspension(serviceCtx(), &quartermasterpb.SetTenantOperatorSuspensionRequest{TenantId: suspendedMember, Suspended: true, Revision: 1})
		if status.Code(err) != codes.NotFound {
			t.Errorf("unknown tenant = %v, want NotFound", err)
		}
	})
}

// An invite revoked between its lookup and its acceptance grants nothing.
func TestAcceptClusterInviteRefusesRevokedInvite(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`FROM quartermaster\.cluster_invites i\s+JOIN`).WillReturnRows(sqlmock.NewRows([]string{"id", "cluster_id", "invited_tenant_id",
		"access_level", "resource_limits", "pricing_model", "owner_tenant_id", "cluster_class", "is_platform_official", "visibility"}).
		AddRow("invite-1", "cluster-1", suspendedMember, "subscriber", []byte("{}"), "free_unmetered", suspendedOwner, "tenant_private", false, "private"))
	mock.ExpectBegin()
	expectSuspension(mock, false)
	mock.ExpectExec(`(?s)SET status = 'accepted'.*AND status = 'pending'`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	_, err := srv.AcceptClusterInvite(serviceCtx(), &quartermasterpb.AcceptClusterInviteRequest{TenantId: suspendedMember, InviteToken: "invite"})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("accept = %v, want PermissionDenied", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
