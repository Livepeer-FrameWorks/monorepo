package grpc

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func tenantCtx(tenantID, role string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	if role != "" {
		ctx = context.WithValue(ctx, ctxkeys.KeyRole, role)
	}
	return ctx
}

func TestUpdateNodeStatus_RejectsTenantWithAccessButNotOwnership(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR SHARE OF c`).WithArgs("edge-1", "00000000-0000-0000-0000-000000000001").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`UPDATE quartermaster\.infrastructure_nodes n[\s\S]*c\.owner_tenant_id = \$3[\s\S]*RETURNING n\.node_id`).
		WithArgs("edge-1", "retired", "00000000-0000-0000-0000-000000000001").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	mock.ExpectQuery(`SELECT EXISTS[\s\S]*c\.owner_tenant_id = \$2[\s\S]*n\.status IN \('retired', 'evicted'\)`).
		WithArgs("edge-1", "00000000-0000-0000-0000-000000000001").
		WillReturnRows(sqlmock.NewRows([]string{"terminal"}).AddRow(false))

	_, err = server.UpdateNodeStatus(tenantCtx("00000000-0000-0000-0000-000000000001", "owner"), &quartermasterpb.UpdateNodeStatusRequest{
		NodeId: "edge-1",
		Status: "retired",
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("status code = %v, want NotFound from owner-scoped query", status.Code(err))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestUpdateNodeStatus_RejectsMemberBeforeStorage(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	_, err = server.UpdateNodeStatus(tenantCtx("00000000-0000-0000-0000-000000000001", "member"), &quartermasterpb.UpdateNodeStatusRequest{
		NodeId: "edge-1", Status: "retired",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("status code = %v, want PermissionDenied", status.Code(err))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("authorization touched storage: %v", err)
	}
}

func TestUpdateNodeStatus_AllowsProviderRoleAcrossActiveClusters(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	clusterID := "cluster-1"
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COALESCE(is_provider, false)
		FROM quartermaster.tenants
		WHERE id = $1
	`)).
		WithArgs("00000000-0000-0000-0000-000000000001").
		WillReturnRows(sqlmock.NewRows([]string{"is_provider"}).AddRow(true))
	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE quartermaster\.infrastructure_nodes n[\s\S]*c\.is_active = true[\s\S]*RETURNING n\.node_id, n\.cluster_id`).
		WithArgs("edge-1", "maintenance", clusterID).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id"}).AddRow("edge-1", clusterID))
	mock.ExpectExec(`(?s)UPDATE quartermaster\.service_instances si\s+SET health_status = 'unhealthy'.*\(svc\.type = 'edge' OR svc\.type LIKE 'edge-%'\).*si\.node_id = \$1`).
		WithArgs("edge-1").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT n\.id, n\.node_id, n\.cluster_id, n\.node_name, n\.node_type[\s\S]*snapshot_cpu_percent[\s\S]*WHERE n\.node_id = \$1 OR n\.id::text = \$1`).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows(queryNodeColumns).AddRow(newQueryNodeRow("uuid-1", "edge-1", clusterID, "edge-1", "edge", "203.0.113.10")...))

	resp, err := server.UpdateNodeStatus(tenantCtx("00000000-0000-0000-0000-000000000001", "provider"), &quartermasterpb.UpdateNodeStatusRequest{
		NodeId:            "edge-1",
		Status:            "maintenance",
		ExpectedClusterId: &clusterID,
	})
	if err != nil {
		t.Fatalf("UpdateNodeStatus: %v", err)
	}
	if resp.GetNode().GetStatus() != "active" {
		t.Fatalf("node status = %q, want re-read node row", resp.GetNode().GetStatus())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestUpdateNodeStatus_FlipsAggregateEdgeInstanceUnhealthy verifies that taking
// a node out of active status flips ALL its edge service instances unhealthy:
// the aggregate `edge` row included, not only the edge-* subtypes. The predicate
// must match `edge` exactly as well as `edge-%`.
func TestUpdateNodeStatus_FlipsAggregateEdgeInstanceUnhealthy(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	clusterID := "cluster-1"
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COALESCE(is_provider, false)
		FROM quartermaster.tenants
		WHERE id = $1
	`)).
		WithArgs("00000000-0000-0000-0000-000000000001").
		WillReturnRows(sqlmock.NewRows([]string{"is_provider"}).AddRow(true))
	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE quartermaster\.infrastructure_nodes n[\s\S]*c\.is_active = true[\s\S]*RETURNING n\.node_id, n\.cluster_id`).
		WithArgs("edge-1", "maintenance", clusterID).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id"}).AddRow("edge-1", clusterID))
	// The unhealthy flip must cover both aggregate `edge` and edge-* subtypes.
	mock.ExpectExec(`(?s)UPDATE quartermaster\.service_instances si\s+SET health_status = 'unhealthy'.*\(svc\.type = 'edge' OR svc\.type LIKE 'edge-%'\).*si\.node_id = \$1`).
		WithArgs("edge-1").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT n\.id, n\.node_id, n\.cluster_id, n\.node_name, n\.node_type[\s\S]*WHERE n\.node_id = \$1 OR n\.id::text = \$1`).
		WithArgs("edge-1").
		WillReturnRows(sqlmock.NewRows(queryNodeColumns).AddRow(newQueryNodeRow("uuid-1", "edge-1", clusterID, "edge-1", "edge", "203.0.113.10")...))

	if _, err := server.UpdateNodeStatus(tenantCtx("00000000-0000-0000-0000-000000000001", "provider"), &quartermasterpb.UpdateNodeStatusRequest{
		NodeId:            "edge-1",
		Status:            "maintenance",
		ExpectedClusterId: &clusterID,
	}); err != nil {
		t.Fatalf("UpdateNodeStatus: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// Deactivating a cluster must not make its nodes impossible to evict, and no
// status that returns a node to service may reach a deactivated cluster.
func TestUpdateNodeStatus_ControlPlaneEvictsInDeactivatedCluster(t *testing.T) {
	for _, ctx := range []context.Context{fingerprintOperatorCtx(), serviceCtx()} {
		for next, activeOnly := range map[string]bool{"evicted": false, "retired": false, "maintenance": true, "active": true} {
			var statement string
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, actual string) error {
				statement = actual
				return nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectBegin()
			mock.ExpectQuery("update").WillReturnError(sql.ErrNoRows)
			mock.ExpectRollback()
			_, err = NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil).
				UpdateNodeStatus(ctx, &quartermasterpb.UpdateNodeStatusRequest{NodeId: "edge-1", Status: next})
			_ = db.Close()
			if status.Code(err) != codes.NotFound {
				t.Fatalf("%s: %v, want NotFound", next, err)
			}
			if got := strings.Contains(statement, "c.is_active = true"); got != activeOnly {
				t.Errorf("%s by %v limited to active clusters=%t, want %t", next, ctxkeys.GetAuthType(ctx), got, activeOnly)
			}
		}
	}
}

func TestUpdateNodeStatus_RejectsTenantAdminAcrossActiveClusters(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()
	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	clusterID := "cluster-1"
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR SHARE OF c`).WithArgs("edge-1", "00000000-0000-0000-0000-000000000001").WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(`UPDATE quartermaster\.infrastructure_nodes n[\s\S]*c\.owner_tenant_id = \$4[\s\S]*RETURNING n\.node_id`).
		WithArgs("edge-1", "maintenance", clusterID, "00000000-0000-0000-0000-000000000001").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	mock.ExpectQuery(`SELECT EXISTS[\s\S]*c\.owner_tenant_id = \$3[\s\S]*n\.status IN \('retired', 'evicted'\)`).
		WithArgs("edge-1", clusterID, "00000000-0000-0000-0000-000000000001").
		WillReturnRows(sqlmock.NewRows([]string{"terminal"}).AddRow(false))

	_, err = server.UpdateNodeStatus(tenantCtx("00000000-0000-0000-0000-000000000001", "admin"), &quartermasterpb.UpdateNodeStatusRequest{
		NodeId:            "edge-1",
		Status:            "maintenance",
		ExpectedClusterId: &clusterID,
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("status code = %v, want NotFound from owner-scoped query", status.Code(err))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
