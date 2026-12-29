package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	evictionTenant           = "00000000-0000-0000-0000-000000000001"
	offlineEveryNodeInstance = `(?s)UPDATE quartermaster\.service_instances si\s+SET health_status = 'unhealthy', status = 'offline'.*WHERE si\.node_id = \$1\s+AND si\.status IS DISTINCT FROM 'stopped'`
)

func requireSQLMet(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The operator may disable the cluster before evicting its nodes, and the
// terminal status must still be written.
func TestTerminalStatusIsWrittenInADisabledCluster(t *testing.T) {
	for _, terminal := range []string{"evicted", "retired"} {
		t.Run(terminal, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			cluster := "cluster-1"
			mock.ExpectBegin()
			mock.ExpectQuery(`(?s)UPDATE quartermaster\.infrastructure_nodes n.*WHERE \(n\.node_id = \$1 OR n\.id::text = \$1\) AND n\.cluster_id = \$3\s+RETURNING`).
				WithArgs("edge-1", terminal, cluster).
				WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id"}).AddRow("edge-1", cluster))
			mock.ExpectExec(offlineEveryNodeInstance).WithArgs("edge-1").WillReturnResult(sqlmock.NewResult(0, 2))
			mock.ExpectCommit()
			mock.ExpectQuery(`WHERE n\.node_id = \$1 OR n\.id::text = \$1`).WithArgs("edge-1").
				WillReturnRows(sqlmock.NewRows(queryNodeColumns).AddRow(newQueryNodeRow("uuid-1", "edge-1", cluster, "edge-1", "edge", "203.0.113.10")...))
			if _, err := srv.UpdateNodeStatus(serviceCtx(), &quartermasterpb.UpdateNodeStatusRequest{
				NodeId: "edge-1", Status: terminal, ExpectedClusterId: &cluster,
			}); err != nil {
				t.Fatalf("UpdateNodeStatus = %v", err)
			}
			requireSQLMet(t, mock)
		})
	}
}

// The status and the instances change together, so a caller that sees success
// has no running instance left, and one that sees an error can run it again.
func TestTerminalStatusRollsBackWhenInstancesCannotGoOffline(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`UPDATE quartermaster\.infrastructure_nodes n`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id"}).AddRow("edge-1", "cluster-1"))
	mock.ExpectExec(`UPDATE quartermaster\.service_instances si`).WillReturnError(errors.New("write refused"))
	mock.ExpectRollback()
	_, err := srv.UpdateNodeStatus(serviceCtx(), &quartermasterpb.UpdateNodeStatusRequest{NodeId: "edge-1", Status: "evicted"})
	if status.Code(err) != codes.Internal {
		t.Fatalf("UpdateNodeStatus = %v, want Internal", err)
	}
	requireSQLMet(t, mock)
}

// An owner may repeat a node's terminal status but not replace it with the
// other one, which would hide that an operator evicted the node.
func TestOwnerCannotReplaceTerminalStatus(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR SHARE OF c`).WillReturnRows(sqlmock.NewRows([]string{"cluster_id"}).AddRow("cluster-1"))
	mock.ExpectQuery(`(?s)UPDATE quartermaster\.infrastructure_nodes n.*AND \(COALESCE\(n\.status, ''\) NOT IN \('retired', 'evicted'\) OR n\.status = \$2\)\s+RETURNING`).
		WithArgs("edge-1", "retired", evictionTenant).WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	mock.ExpectQuery(`SELECT EXISTS[\s\S]*n\.status IN \('retired', 'evicted'\)`).
		WithArgs("edge-1", evictionTenant).WillReturnRows(sqlmock.NewRows([]string{"terminal"}).AddRow(true))
	_, err := srv.UpdateNodeStatus(tenantCtx(evictionTenant, "owner"), &quartermasterpb.UpdateNodeStatusRequest{NodeId: "edge-1", Status: "retired"})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("UpdateNodeStatus = %v, want PermissionDenied", err)
	}
	requireSQLMet(t, mock)
}

// The write itself checks the locked node, so neither a named node, a node
// matched by address, nor the node an existing instance belongs to comes back.
func TestBootstrapServiceRefusesTerminalNode(t *testing.T) {
	const guard = `(?s).*EXISTS \(\s*SELECT 1 FROM quartermaster\.infrastructure_nodes n.*NOT IN \('retired', 'evicted'\)\s+FOR SHARE OF n`
	for _, existing := range []bool{true, false} {
		name := map[bool]string{true: "existing instance", false: "new instance"}[existing]
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectQuery(`SELECT is_active`).WithArgs("cluster-1").WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
			expectSuspension(mock, false)
			mock.ExpectBegin()
			mock.ExpectExec(`pg_advisory_xact_lock`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`FROM quartermaster\.services`).WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("bridge"))
			mock.ExpectCommit()
			mock.ExpectQuery(`(?s)SELECT node_id.*ORDER BY COALESCE\(status, ''\) IN \('retired', 'evicted'\), node_id`).
				WithArgs("cluster-1", "10.0.0.1").WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("edge-1"))
			expectServicePolicy(mock, "edge-1", "10.0.0.1", "{}")
			instances := sqlmock.NewRows([]string{"id", "instance_id"})
			if existing {
				instances.AddRow("uuid-1", "inst-1")
			}
			mock.ExpectQuery(`SELECT id::text, instance_id`).WillReturnRows(instances)
			if existing {
				mock.ExpectExec(`UPDATE quartermaster\.service_instances` + guard).WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectExec(`INSERT INTO quartermaster\.service_instances` + guard).WillReturnResult(sqlmock.NewResult(0, 0))
			}
			cluster := "cluster-1"
			_, err := srv.BootstrapService(serviceCtx(), &quartermasterpb.BootstrapServiceRequest{
				Type: "bridge", ClusterId: &cluster, Port: 18000, Host: "10.0.0.1", Protocol: "http",
			})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("BootstrapService = %v, want FailedPrecondition", err)
			}
			requireSQLMet(t, mock)
		})
	}
}

func TestBootstrapInfrastructureNodeRefusesTerminalNode(t *testing.T) {
	token := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT id, tenant_id::text`).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cluster_id", "usage_limit", "usage_count", "expires_at", "expected_ip", "metadata"}).
			AddRow("tok-1", "tenant-1", "cluster-1", nil, int32(0), time.Now().Add(time.Hour), nil, `{"role":"core"}`))
	}
	for name, test := range map[string]struct {
		expect func(sqlmock.Sqlmock)
		req    *quartermasterpb.BootstrapInfrastructureNodeRequest
	}{
		"same node id": {
			expect: func(mock sqlmock.Sqlmock) {
				token(mock)
				expectSuspension(mock, false)
				mock.ExpectQuery(`(?s)FROM quartermaster\.infrastructure_nodes WHERE node_id = \$1\s+FOR SHARE`).WithArgs("node-1").
					WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "wireguard_ip", "wireguard_listen_port", "status"}).
						AddRow("cluster-1", "10.88.0.2", int32(51820), "evicted"))
			},
			req: &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "core", NodeId: strPtr("node-1")},
		},
		"replayed enrollment": {
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(`FROM quartermaster\.bootstrap_tokens`).
					WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "cluster_id", "expires_at", "expected_ip"}).AddRow("tenant-1", "cluster-1", time.Now().Add(time.Hour), nil))
				mock.ExpectQuery(`(?s)SELECT n\.cluster_id, n\.wireguard_public_key.*WHERE n\.node_id = \$1\s+FOR SHARE OF n`).WithArgs("node-1").
					WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "wireguard_public_key", "wireguard_ip", "wireguard_listen_port", "owner_tenant_id", "status"}).
						AddRow("cluster-1", "pub-1", "10.88.0.2", int32(51820), nil, "retired"))
			},
			req: &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "core", NodeId: strPtr("node-1"), WireguardPublicKey: strPtr("pub-1")},
		},
		"new node id with the same mesh key": {
			expect: func(mock sqlmock.Sqlmock) {
				token(mock)
				expectSuspension(mock, false)
				mock.ExpectQuery(`FROM quartermaster\.infrastructure_nodes WHERE node_id = \$1`).WillReturnError(sql.ErrNoRows)
				mock.ExpectQuery(`(?s)SELECT EXISTS.*wireguard_public_key = \$1.*status IN \('retired', 'evicted'\)`).WithArgs("pub-1").
					WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			},
			req: &quartermasterpb.BootstrapInfrastructureNodeRequest{Token: "t", NodeType: "core", WireguardPublicKey: strPtr("pub-1")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, mock := newMockQuartermasterServer(t)
			mock.ExpectBegin()
			test.expect(mock)
			mock.ExpectRollback()
			_, err := srv.BootstrapInfrastructureNode(context.Background(), test.req)
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("BootstrapInfrastructureNode = %v, want PermissionDenied", err)
			}
			requireSQLMet(t, mock)
		})
	}
}

func TestListTerminalNodesIsForServicesOnly(t *testing.T) {
	srv, _, mock := newMockQuartermasterServer(t)
	req := &quartermasterpb.ListTerminalNodesRequest{NodeIds: []string{"edge-1", "edge-2"}}
	if _, err := srv.ListTerminalNodes(tenantCtx(evictionTenant, "owner"), req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant ListTerminalNodes = %v, want PermissionDenied", err)
	}
	mock.ExpectQuery(`FROM quartermaster\.infrastructure_nodes n`).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "terminal", "terminal_at", "unreported"}).
			AddRow("edge-1", false, nil, false).AddRow("edge-2", true, nil, false))
	resp, err := srv.ListTerminalNodes(serviceCtx(), req)
	if err != nil || len(resp.GetNodeIds()) != 1 || resp.GetNodeIds()[0] != "edge-2" {
		t.Fatalf("ListTerminalNodes = %v, %v; want edge-2", resp, err)
	}
	requireSQLMet(t, mock)
}
