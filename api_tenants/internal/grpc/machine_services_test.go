package grpc

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const nodeServicePolicyQuery = `(?s)SELECT COALESCE\(host\(wireguard_ip\), ''\)::text AS wireguard_ip,\s+platform_services`

// expectServicePolicy answers which services the manifest runs on a machine,
// as the PostgreSQL array literal services.
func expectServicePolicy(mock sqlmock.Sqlmock, nodeID, wireguardIP, services string) {
	mock.ExpectQuery(nodeServicePolicyQuery).WithArgs(nodeID).
		WillReturnRows(sqlmock.NewRows([]string{"wireguard_ip", "platform_services"}).AddRow(wireguardIP, services))
}

func newMachineServicesServer(t *testing.T) (*QuartermasterServer, sqlmock.Sqlmock, *ServerMetrics) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	metrics := &ServerMetrics{
		MachineCallerRefusals: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "refusals"}, []string{"operation", "reason"}),
		MachineServiceUnknown: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "unknown"}, []string{"service"}),
	}
	return NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, metrics), mock, metrics
}

// expectRegistrationUpTo answers what BootstrapService reads before it decides
// whether the machine may run the service.
func expectRegistrationUpTo(mock sqlmock.Sqlmock, service string, nodeID any) {
	mock.ExpectQuery("SELECT is_active").WithArgs("cluster-1").WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
	if nodeID != nil {
		mock.ExpectQuery(`SELECT cluster_id,\s+COALESCE`).WithArgs(nodeID).
			WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "addr"}).AddRow("cluster-1", "10.88.0.2"))
		mock.ExpectQuery("SELECT is_active").WithArgs("cluster-1").WillReturnRows(sqlmock.NewRows([]string{"is_active"}).AddRow(true))
	}
	expectSuspension(mock, false)
	mock.ExpectBegin()
	mock.ExpectExec("SELECT pg_advisory_xact_lock").WithArgs(service).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT service_id FROM quartermaster.services").WithArgs(service).
		WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow(service))
	mock.ExpectCommit()
	if nodeID == nil {
		mock.ExpectQuery("SELECT node_id\\s+FROM quartermaster.infrastructure_nodes").
			WillReturnRows(sqlmock.NewRows([]string{"node_id"}).AddRow("node-1"))
	}
}

func expectRegistrationWritten(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("SELECT id::text, instance_id FROM quartermaster.service_instances").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO quartermaster.service_instances").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT owner_tenant_id FROM quartermaster.infrastructure_clusters").WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(`UPDATE quartermaster.service_instances\s+SET status = 'stopped'`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`(?s)SELECT.*FROM quartermaster\.infrastructure_nodes.*WHERE n\.node_id = \$1`).WillReturnError(sql.ErrNoRows)
}

func registerOn(node *string, service string) *quartermasterpb.BootstrapServiceRequest {
	return &quartermasterpb.BootstrapServiceRequest{Type: service, ClusterId: strPtr("cluster-1"), NodeId: node,
		AdvertiseHost: strPtr("10.88.0.2"), Port: 18001, Protocol: "http", Version: "v1"}
}

// A machine with a service list registers only the platform services on it, and
// only from its own private address.
func TestBootstrapServiceFollowsTheMachinesServiceList(t *testing.T) {
	const listed = "{commodore,privateer}"
	for _, tc := range []struct {
		name, service, services string
		ctx                     context.Context
		refused, reason         string
		unknown                 bool
	}{
		{name: "listed, from the machine", service: "commodore", services: listed, ctx: fromAddress(serviceCtx(), "10.88.0.2")},
		{name: "listed, from another machine", service: "commodore", services: listed, ctx: fromAddress(serviceCtx(), "10.88.0.9"), refused: "private network address", reason: "wrong_address"},
		{name: "listed, over loopback", service: "commodore", services: listed, ctx: fromAddress(serviceCtx(), "127.0.0.1"), refused: "private network address", reason: "wrong_address"},
		{name: "not listed, from the machine", service: "purser", services: listed, ctx: fromAddress(serviceCtx(), "10.88.0.2"), refused: "does not run", reason: "unlisted_service"},
		{name: "not listed, by an operator", service: "purser", services: listed, ctx: fingerprintOperatorCtx(), refused: "does not run", reason: "unlisted_service"},
		{name: "listed, by an operator", service: "commodore", services: listed, ctx: fingerprintOperatorCtx()},
		{name: "another spelling", service: "Purser", services: listed, ctx: fromAddress(serviceCtx(), "10.88.0.2"), refused: "does not run", reason: "unlisted_service"},
		{name: "no list", service: "commodore", services: "{}", ctx: fromAddress(serviceCtx(), "172.18.0.4"), unknown: true},
	} {
		for _, node := range []struct {
			name string
			id   *string
		}{{"named node", strPtr("node-1")}, {"node found by address", nil}} {
			t.Run(tc.name+"/"+node.name, func(t *testing.T) {
				server, mock, metrics := newMachineServicesServer(t)
				var nodeArg any
				if node.id != nil {
					nodeArg = *node.id
				}
				expectRegistrationUpTo(mock, tc.service, nodeArg)
				expectServicePolicy(mock, "node-1", "10.88.0.2", tc.services)
				if tc.refused == "" {
					expectRegistrationWritten(mock)
				}
				_, err := server.BootstrapService(tc.ctx, registerOn(node.id, tc.service))
				if tc.refused == "" {
					if err != nil {
						t.Fatalf("BootstrapService = %v, want it registered", err)
					}
				} else if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("BootstrapService = %v, want FailedPrecondition naming %q", err, tc.refused)
				}
				if got := testutil.CollectAndCount(metrics.MachineCallerRefusals); (got == 1) != (tc.reason != "") {
					t.Fatalf("%d refusal series", got)
				}
				if tc.reason != "" && testutil.ToFloat64(metrics.MachineCallerRefusals.WithLabelValues("bootstrap_service", tc.reason)) != 1 {
					t.Fatalf("refusal not counted as %s", tc.reason)
				}
				if got := testutil.CollectAndCount(metrics.MachineServiceUnknown); (got == 1) != tc.unknown {
					t.Fatalf("%d series of machines without a list", got)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// Foghorn registers the capabilities of edges, which are not platform services,
// from its own address.
func TestBootstrapServiceTakesEdgeCapabilitiesFromFoghorn(t *testing.T) {
	for _, capability := range []string{"edge-egress", "edge-ingest", "edge-storage", "edge-processing"} {
		t.Run(capability, func(t *testing.T) {
			server, mock, metrics := newMachineServicesServer(t)
			expectRegistrationUpTo(mock, capability, "edge-1")
			expectRegistrationWritten(mock)
			if _, err := server.BootstrapService(fromAddress(serviceCtx(), "10.88.0.9"), registerOn(strPtr("edge-1"), capability)); err != nil {
				t.Fatal(err)
			}
			if testutil.CollectAndCount(metrics.MachineServiceUnknown) != 0 {
				t.Fatal("counted as a machine without a list")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
