package grpc

import (
	"context"
	"database/sql"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

func newMockQuartermasterServer(t *testing.T) (*QuartermasterServer, *sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &QuartermasterServer{db: db, logger: logrus.New(), eventTokenHasher: testEventTokenHasher(t)}, db, mock
}

func expectActiveTokenCluster(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`FROM quartermaster\.infrastructure_clusters\s+WHERE cluster_id = \$1\s+FOR SHARE`).
		WithArgs("cluster-1").WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
}

func expectEdgeTokenScope(mock sqlmock.Sqlmock, clusterID string, clusterActive, tenantActive bool) {
	mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM quartermaster\.infrastructure_clusters`).
		WithArgs(clusterID, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_active", "tenant_active"}).AddRow(clusterActive, tenantActive))
}

func TestValidateBootstrapTokenRefusesUnusableEdgeScopeBeforeConsuming(t *testing.T) {
	for _, test := range []struct {
		reason                      string
		clusterID                   any
		clusterActive, tenantActive bool
	}{
		{"cluster_missing", nil, false, false},
		{"cluster_inactive", "cluster-1", false, true},
		{"tenant_inactive", "cluster-1", true, false},
	} {
		t.Run(test.reason, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT kind, tenant_id, cluster_id`).WithArgs(hashBootstrapToken("bt_edge")).
				WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
					AddRow("edge_node", "tenant-1", test.clusterID, nil, time.Now().Add(time.Hour), nil, int32(0), nil, []byte(`{}`)))
			if clusterID, ok := test.clusterID.(string); ok {
				expectEdgeTokenScope(mock, clusterID, test.clusterActive, test.tenantActive)
			}
			resp, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "bt_edge", Consume: true})
			if err != nil || resp.GetValid() || resp.GetReason() != test.reason {
				t.Fatalf("validation = %v, %v, want reason %q", resp, err, test.reason)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestValidateBootstrapTokenConsumeRaceRejected(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)

	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT kind, tenant_id, cluster_id, expected_ip::text, expires_at, usage_limit, usage_count, used_at, COALESCE(metadata, '{}'::jsonb)
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1
	`)).
		WithArgs(hashBootstrapToken("bt_edge")).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
			AddRow("edge_node", "tenant-1", "cluster-1", nil, expiresAt, nil, int32(0), nil, []byte(`{}`)))
	expectEdgeTokenScope(mock, "cluster-1", true, true)

	mock.ExpectExec(regexp.QuoteMeta(`
			UPDATE quartermaster.bootstrap_tokens
			SET usage_count = usage_count + 1, used_at = NOW()
			WHERE token_hash = $1
			  AND expires_at > NOW()
			  AND (
				(usage_limit IS NULL AND used_at IS NULL) OR
				(usage_limit IS NOT NULL AND usage_count < usage_limit)
			  )
		`)).
		WithArgs(hashBootstrapToken("bt_edge")).
		WillReturnResult(sqlmock.NewResult(0, 0))

	resp, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{
		Token:   "bt_edge",
		Consume: true,
	})
	if err != nil {
		t.Fatalf("ValidateBootstrapToken returned unexpected error: %v", err)
	}
	if resp.GetValid() {
		t.Fatal("expected token consume race to return invalid response")
	}
	if got := resp.GetReason(); got != "already_used" {
		t.Fatalf("expected reason already_used, got %q", got)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestCreateEnrollmentTokenRejectsCrossTenantRequest(t *testing.T) {
	srv, _, _ := newMockQuartermasterServer(t)

	ctx := tenantCtx("tenant-caller", "owner")
	_, err := srv.CreateEnrollmentToken(ctx, &quartermasterpb.CreateEnrollmentTokenRequest{
		ClusterId: "cluster-1",
		TenantId:  ptr("tenant-other"),
	})
	if err == nil {
		t.Fatal("expected permission error for tenant mismatch")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", status.Code(err))
	}
}

func TestCreateEnrollmentTokenRejectsSubscriberAccess(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)

	mock.ExpectQuery(regexp.QuoteMeta(`
			SELECT EXISTS (
				SELECT 1 FROM quartermaster.infrastructure_clusters
				WHERE cluster_id = $1 AND owner_tenant_id = $2 AND is_active = true
				UNION
				SELECT 1 FROM quartermaster.tenant_cluster_access tca
				JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = tca.cluster_id
				WHERE tca.cluster_id = $1
				  AND tca.tenant_id = $2
				  AND tca.access_level = 'owner'
				  AND tca.subscription_status = 'active'
				  AND tca.is_active = true
				  AND c.is_active = true
			)
		`)).
		WithArgs("cluster-1", "tenant-subscriber").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

	ctx := tenantCtx("tenant-subscriber", "owner")
	_, err := srv.CreateEnrollmentToken(ctx, &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: "cluster-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("status code = %v, want PermissionDenied", status.Code(err))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestCreateEnrollmentTokenRejectsTenantAdminSubscriberAccess(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)

	mock.ExpectQuery(regexp.QuoteMeta(`
			SELECT EXISTS (
				SELECT 1 FROM quartermaster.infrastructure_clusters
				WHERE cluster_id = $1 AND owner_tenant_id = $2 AND is_active = true
				UNION
				SELECT 1 FROM quartermaster.tenant_cluster_access tca
				JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = tca.cluster_id
				WHERE tca.cluster_id = $1
				  AND tca.tenant_id = $2
				  AND tca.access_level = 'owner'
				  AND tca.subscription_status = 'active'
				  AND tca.is_active = true
				  AND c.is_active = true
			)
		`)).
		WithArgs("cluster-1", "tenant-subscriber").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

	ctx := tenantCtx("tenant-subscriber", "admin")
	_, err := srv.CreateEnrollmentToken(ctx, &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: "cluster-1"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("status code = %v, want PermissionDenied", status.Code(err))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestCreateEnrollmentTokenAllowsOwnerAccess(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)

	mock.ExpectQuery(regexp.QuoteMeta(`
			SELECT EXISTS (
				SELECT 1 FROM quartermaster.infrastructure_clusters
				WHERE cluster_id = $1 AND owner_tenant_id = $2 AND is_active = true
				UNION
				SELECT 1 FROM quartermaster.tenant_cluster_access tca
				JOIN quartermaster.infrastructure_clusters c ON c.cluster_id = tca.cluster_id
				WHERE tca.cluster_id = $1
				  AND tca.tenant_id = $2
				  AND tca.access_level = 'owner'
				  AND tca.subscription_status = 'active'
				  AND tca.is_active = true
				  AND c.is_active = true
			)
		`)).
		WithArgs("cluster-1", "tenant-owner").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectBegin()
	expectActiveTokenCluster(mock)
	mock.ExpectExec(regexp.QuoteMeta(`
			INSERT INTO quartermaster.bootstrap_tokens (
				id, token_hash, token_prefix, kind, name, tenant_id, cluster_id, expires_at, created_by, created_at
			) VALUES ($1, $2, $3, 'edge_node', $4, $5, $6, $7, $5, NOW())
		`)).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "Enrollment token for cluster-1", "tenant-owner", "cluster-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	ctx := tenantCtx("tenant-owner", "owner")
	resp, err := srv.CreateEnrollmentToken(ctx, &quartermasterpb.CreateEnrollmentTokenRequest{ClusterId: "cluster-1"})
	if err != nil {
		t.Fatalf("CreateEnrollmentToken: %v", err)
	}
	if resp.GetToken().GetTenantId() != "tenant-owner" {
		t.Fatalf("tenant_id = %q, want tenant-owner", resp.GetToken().GetTenantId())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestCreateEnrollmentTokenRetriesRetryablePostgresError(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)

	mock.ExpectQuery(regexp.QuoteMeta(`
				SELECT EXISTS (
					SELECT 1 FROM quartermaster.infrastructure_clusters
					WHERE cluster_id = $1 AND is_active = true
				)
			`)).
		WithArgs("cluster-1").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	insertQuery := regexp.QuoteMeta(`
			INSERT INTO quartermaster.bootstrap_tokens (
				id, token_hash, token_prefix, kind, name, tenant_id, cluster_id, expires_at, created_by, created_at
			) VALUES ($1, $2, $3, 'edge_node', $4, $5, $6, $7, $5, NOW())
		`)
	mock.ExpectBegin()
	expectActiveTokenCluster(mock)
	mock.ExpectExec(insertQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "edge provision: edge-eu-1", "tenant-owner", "cluster-1", sqlmock.AnyArg()).
		WillReturnError(&pq.Error{Code: "40001", Message: "schema version mismatch for table x: expected 92, got 91"})
	mock.ExpectRollback()
	mock.ExpectBegin()
	expectActiveTokenCluster(mock)
	mock.ExpectExec(insertQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "edge provision: edge-eu-1", "tenant-owner", "cluster-1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	ctx := context.WithValue(serviceCtx(), ctxkeys.KeyAuthType, "service")
	resp, err := srv.CreateEnrollmentToken(ctx, &quartermasterpb.CreateEnrollmentTokenRequest{
		ClusterId: "cluster-1",
		TenantId:  ptr("tenant-owner"),
		Name:      ptr("edge provision: edge-eu-1"),
	})
	if err != nil {
		t.Fatalf("CreateEnrollmentToken: %v", err)
	}
	if resp.GetToken().GetToken() == "" {
		t.Fatal("expected generated token")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestValidateBootstrapTokenRetriesRetryablePostgresError(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)
	tokenQuery := regexp.QuoteMeta(`
			SELECT kind, tenant_id, cluster_id, expected_ip::text, expires_at, usage_limit, usage_count, used_at, COALESCE(metadata, '{}'::jsonb)
			FROM quartermaster.bootstrap_tokens
			WHERE token_hash = $1
		`)

	mock.ExpectQuery(tokenQuery).
		WithArgs(hashBootstrapToken("bt_edge")).
		WillReturnError(&pq.Error{Code: "40001", Message: "schema version mismatch for table x: expected 92, got 91"})
	mock.ExpectQuery(tokenQuery).
		WithArgs(hashBootstrapToken("bt_edge")).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
			AddRow("service", "tenant-1", nil, nil, expiresAt, nil, int32(0), nil, []byte(`{}`)))

	resp, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "bt_edge"})
	if err != nil {
		t.Fatalf("ValidateBootstrapToken: %v", err)
	}
	if !resp.GetValid() {
		t.Fatalf("expected valid token, got reason %q", resp.GetReason())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestLookupClusterFoghornGRPCRetriesRetryablePostgresError(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	lookupQuery := regexp.QuoteMeta(`
			SELECT si.advertise_host || ':' || si.port
			FROM quartermaster.service_instances si
			JOIN quartermaster.service_cluster_assignments sca ON sca.service_instance_id = si.id
			JOIN quartermaster.services svc ON svc.service_id = si.service_id
			WHERE sca.cluster_id = $1
			  AND sca.is_active = true
			  AND si.status = 'running'
			  AND si.health_status = 'healthy'
			  AND si.protocol = 'grpc'
			  AND si.metadata->>'foghorn_listener' = 'internal_control'
			  AND svc.type = 'foghorn'
			ORDER BY si.updated_at DESC, si.id ASC
			LIMIT 1
		`)

	mock.ExpectQuery(lookupQuery).
		WithArgs("media-eu-1").
		WillReturnError(&pq.Error{Code: "40001", Message: "schema version mismatch for table x: expected 92, got 91"})
	mock.ExpectQuery(lookupQuery).
		WithArgs("media-eu-1").
		WillReturnRows(sqlmock.NewRows([]string{"addr"}).AddRow("foghorn.internal:18019"))

	addr, err := srv.lookupClusterFoghornGRPC(serviceCtx(), "media-eu-1")
	if err != nil {
		t.Fatalf("lookupClusterFoghornGRPC: %v", err)
	}
	if addr != "foghorn.internal:18019" {
		t.Fatalf("addr = %q, want foghorn.internal:18019", addr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestPublicFoghornGRPCAddrUsesExternalEdgeListener(t *testing.T) {
	addr := publicFoghornGRPCAddr("media-eu-1", "https://frameworks.network/", 18129)
	if addr != "foghorn.media-eu-1.frameworks.network:18129" {
		t.Fatalf("addr = %q, want public Foghorn external listener", addr)
	}
}

func TestLookupClusterPublicFoghornGRPCUsesRegisteredExternalPort(t *testing.T) {
	for name, tc := range map[string]struct {
		rows *sqlmock.Rows
		want string
	}{
		"registered by the control listener": {rows: sqlmock.NewRows([]string{"port"}).AddRow("18129"), want: "foghorn.media-eu-1.frameworks.network:18129"},
		// A Foghorn that registered before it carried the port.
		"not registered": {rows: sqlmock.NewRows([]string{"port"}), want: "foghorn.media-eu-1.frameworks.network:18029"},
	} {
		srv, _, mock := newMockQuartermasterServer(t)
		mock.ExpectQuery(`SELECT COALESCE\(NULLIF\(c\.base_url`).
			WithArgs("media-eu-1").
			WillReturnRows(sqlmock.NewRows([]string{"root"}).AddRow("frameworks.network"))
		mock.ExpectQuery(`(?s)si\.metadata->>'external_grpc_port'.*si\.metadata->>'foghorn_listener' = 'internal_control'`).
			WithArgs("media-eu-1").
			WillReturnRows(tc.rows)
		addr, err := srv.lookupClusterPublicFoghornGRPC(serviceCtx(), "media-eu-1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if addr != tc.want {
			t.Errorf("%s: addr = %q, want %q", name, addr, tc.want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: unmet SQL expectations: %v", name, err)
		}
	}
}

func TestBootstrapEdgeNode_ServedClusterValidation(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	expiresAt := time.Now().Add(time.Hour)

	tokenQuery := regexp.QuoteMeta(`
		SELECT id, tenant_id::text, COALESCE(cluster_id, ''), usage_limit, usage_count, expires_at, expected_ip::text
		FROM quartermaster.bootstrap_tokens
		WHERE token_hash = $1 AND kind = 'edge_node'
		  AND (
		    (usage_limit IS NULL AND used_at IS NULL) OR
		    (usage_limit IS NOT NULL AND usage_count < usage_limit)
		  )
		FOR UPDATE
	`)

	t.Run("rejects token bound to unserved cluster", func(t *testing.T) {
		mock.ExpectBegin()
		mock.ExpectQuery(tokenQuery).
			WithArgs(hashBootstrapToken("tok-1")).
			WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("id-1", "tenant-1", "cluster-X", nil, int32(0), expiresAt, nil))
		mock.ExpectRollback()

		clusterA := "cluster-a"
		_, err := srv.BootstrapEdgeNode(serviceCtx(), &quartermasterpb.BootstrapEdgeNodeRequest{
			Token:            "tok-1",
			Hostname:         "node-1",
			TargetClusterId:  &clusterA,
			ServedClusterIds: []string{"cluster-a", "cluster-b"},
		})
		if err == nil {
			t.Fatal("expected PermissionDenied for unserved cluster")
		}
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("expected PermissionDenied, got %v: %v", status.Code(err), err)
		}
	})

	t.Run("accepts token bound to served cluster", func(t *testing.T) {
		mock.ExpectBegin()
		mock.ExpectQuery(tokenQuery).
			WithArgs(hashBootstrapToken("tok-2")).
			WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip"}).
				AddRow("id-2", "tenant-1", "cluster-b", nil, int32(0), expiresAt, nil))
		// Node lookup (not found → insert)
		expectActiveEnrollmentScope(mock, "cluster-b", "tenant-1")
		mock.ExpectQuery(lockEdgeEnrollmentNodeQuery).
			WillReturnError(sql.ErrNoRows)
		expectNoTerminalIdentity(mock)
		// Node insert (includes latitude, longitude from geoip)
		mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO quartermaster.infrastructure_nodes`)).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "cluster-b", sqlmock.AnyArg(), nil, nil, nil).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO quartermaster.node_fingerprints`)).
			WithArgs("tenant-1", "node-2", "machine-sha", "", testNodeIdentityPublicKey(), sqlmock.AnyArg(), "{}").
			WillReturnResult(sqlmock.NewResult(0, 1))
		// Token update
		mock.ExpectExec(regexp.QuoteMeta(`UPDATE quartermaster.bootstrap_tokens`)).
			WithArgs(sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		clusterA := "cluster-a"
		resp, err := srv.BootstrapEdgeNode(serviceCtx(), &quartermasterpb.BootstrapEdgeNodeRequest{
			Token:                        "tok-2",
			Hostname:                     "node-2",
			TargetClusterId:              &clusterA,
			ServedClusterIds:             []string{"cluster-a", "cluster-b"},
			MachineIdSha256:              ptr("machine-sha"),
			NodeIdentityPublicKeyEd25519: testNodeIdentityPublicKey(),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.GetClusterId() != "cluster-b" {
			t.Fatalf("expected cluster-b, got %q", resp.GetClusterId())
		}
	})

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestValidateBootstrapTokenSeparatesRendezvousFromPrivateIdentity(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectQuery(`SELECT kind, tenant_id, cluster_id`).WithArgs(hashBootstrapToken("bt_private")).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "tenant_id", "cluster_id", "expected_ip", "expires_at", "usage_limit", "usage_count", "used_at", "metadata"}).
			AddRow("edge_node", "tenant-1", "private-new", nil, time.Now().Add(time.Hour), nil, int32(0), nil, []byte(`{}`)))
	expectEdgeTokenScope(mock, "private-new", true, true)
	mock.ExpectQuery(`SELECT COALESCE\(NULLIF\(c\.base_url`).WithArgs("private-new").WillReturnRows(sqlmock.NewRows([]string{"root"}).AddRow("frameworks.network"))
	mock.ExpectQuery(`(?s)si\.metadata->>'external_grpc_port'`).WithArgs("private-new").WillReturnRows(sqlmock.NewRows([]string{"port"}).AddRow("18029"))
	mock.ExpectQuery(`SELECT control\.cluster_id`).WithArgs("private-new", "tenant-1").WillReturnRows(sqlmock.NewRows([]string{"cell", "root"}).AddRow("media-us-1", "frameworks.network"))
	mock.ExpectQuery(`(?s)si\.metadata->>'external_grpc_port'`).WithArgs("media-us-1").WillReturnRows(sqlmock.NewRows([]string{"port"}).AddRow("18029"))
	response, err := srv.ValidateBootstrapToken(serviceCtx(), &quartermasterpb.ValidateBootstrapTokenRequest{Token: "bt_private"})
	if err != nil {
		t.Fatal(err)
	}
	if !response.Valid || response.GetClusterId() != "private-new" || response.GetTenantId() != "tenant-1" {
		t.Fatalf("token binding changed: %v", response)
	}
	field := response.ProtoReflect().Descriptor().Fields().ByName("bootstrap_foghorn_grpc_addr")
	if field == nil {
		t.Fatal("bootstrap advertises only the unready private identity; no trusted rendezvous contract")
	}
	if got := response.ProtoReflect().Get(field).String(); got != "foghorn.media-us-1.frameworks.network:18029" {
		t.Fatalf("bootstrap rendezvous=%q", got)
	}
	if response.GetFoghornGrpcAddr() != "foghorn.private-new.frameworks.network:18029" {
		t.Fatal("persistent private identity was replaced by the cell")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
