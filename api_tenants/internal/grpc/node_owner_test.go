package grpc

import (
	"context"
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGetNodeOwner_FormatsIPv6FoghornAddress(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("FROM quartermaster.infrastructure_nodes").
		WithArgs("node-v6").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "cluster_name", "owner_tenant_id", "name", "node_status", "cluster_is_active", "advertise_host", "port"}).
			AddRow("node-v6", "cluster-1", "Cluster One", "tenant-1", "Tenant One", "active", true, "2001:db8::20", int32(50051)))

	server := &QuartermasterServer{db: db, logger: logrus.New()}
	resp, err := server.GetNodeOwner(serviceCtx(), &quartermasterpb.GetNodeOwnerRequest{NodeId: "node-v6"})
	if err != nil {
		t.Fatalf("GetNodeOwner returned error: %v", err)
	}

	if resp.GetFoghornGrpcAddr() != "[2001:db8::20]:50051" {
		t.Fatalf("unexpected foghorn addr: %s", resp.GetFoghornGrpcAddr())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestGetNodeOwnerReturnsFoghornControlListener(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	controlListenerFilter := `(?s)AND si\.metadata->>'foghorn_listener' = 'internal_control' AND COALESCE.*ORDER BY si\.updated_at DESC.*FROM quartermaster\.infrastructure_nodes`
	mock.ExpectQuery(controlListenerFilter).
		WithArgs("edge-eu-1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "cluster_name", "owner_tenant_id", "name", "node_status", "cluster_is_active", "advertise_host", "port"}).
			AddRow("edge-eu-1", "media-eu-1", "Media EU", "tenant-1", "Tenant One", "active", true, "10.88.158.227", int32(18019)))

	server := &QuartermasterServer{db: db, logger: logrus.New()}
	resp, err := server.GetNodeOwner(serviceCtx(), &quartermasterpb.GetNodeOwnerRequest{NodeId: "edge-eu-1"})
	if err != nil {
		t.Fatalf("GetNodeOwner returned error: %v", err)
	}
	if resp.GetFoghornGrpcAddr() != "10.88.158.227:18019" {
		t.Fatalf("unexpected foghorn addr: %s", resp.GetFoghornGrpcAddr())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestGetNodeOwner_NotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("FROM quartermaster.infrastructure_nodes").
		WithArgs("node-missing").
		WillReturnError(sql.ErrNoRows)

	server := &QuartermasterServer{db: db, logger: logrus.New()}
	_, err = server.GetNodeOwner(serviceCtx(), &quartermasterpb.GetNodeOwnerRequest{NodeId: "node-missing"})
	assertGRPCCode(t, err, codes.NotFound)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// The registry UUID that a node's global ID carries resolves to the same owner,
// status and cluster state as its logical ID, and hides a foreign node.
func TestGetNodeOwnerResolvesRegistryUUID(t *testing.T) {
	const registryID = "5b1f0e6e-6a86-4a42-9d3c-0d4b3f1f7a10"
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want codes.Code
	}{
		{"service", serviceCtx(), codes.OK},
		{"owner tenant", ownerCtx("tenant-1"), codes.OK},
		{"foreign tenant", ownerCtx("tenant-2"), codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("GetNodeOwnerRecord").WithArgs(registryID).WillReturnError(sql.ErrNoRows)
			mock.ExpectQuery("GetNodeIDByRegistryID").WithArgs(registryID).
				WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("edge-1"))
			mock.ExpectQuery("GetNodeOwnerRecord").WithArgs("edge-1").
				WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "cluster_name", "owner_tenant_id", "name", "node_status", "cluster_is_active", "advertise_host", "port"}).
					AddRow("edge-1", "cluster-1", "Cluster One", "tenant-1", "Tenant One", "evicted", false, nil, nil))
			server := &QuartermasterServer{db: db, logger: logrus.New()}
			resp, err := server.GetNodeOwner(tc.ctx, &quartermasterpb.GetNodeOwnerRequest{NodeId: registryID})
			if status.Code(err) != tc.want {
				t.Fatalf("GetNodeOwner() = %v, want %v", err, tc.want)
			}
			if tc.want == codes.OK && (resp.GetNodeId() != "edge-1" || resp.GetNodeStatus() != "evicted" || resp.GetClusterIsActive()) {
				t.Fatalf("unexpected owner record: %+v", resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func ownerCtx(tenantID string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-"+tenantID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
	return context.WithValue(ctx, ctxkeys.KeyRole, "owner")
}
