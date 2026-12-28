package grpc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

// nodeSnapshotTestColumns mirrors the snapshot columns the production
// SELECTs append after `..., updated_at`. Tests append these to nodeColumns
// / queryNodeColumns so the row width matches the production scanner.
var nodeSnapshotTestColumns = []string{
	"snapshot_cpu_percent", "snapshot_ram_used_bytes", "snapshot_ram_total_bytes",
	"snapshot_disk_used_bytes", "snapshot_disk_total_bytes", "snapshot_uptime_seconds", "snapshot_at",
}

// nodeColumns matches the SELECT column order in the node list adapter.
var nodeColumns = append(append([]string{
	"id", "node_id", "cluster_id", "node_name", "node_type",
	"internal_ip", "external_ip", "wireguard_ip", "wireguard_public_key", "wireguard_listen_port",
	"region", "availability_zone", "latitude", "longitude",
	"cpu_cores", "memory_gb", "disk_gb",
	"last_heartbeat", "enrollment_origin", "applied_mesh_revision", "status", "created_at", "updated_at",
	"owner_tenant_id",
}, nodeSnapshotTestColumns...), "egress_budget_bytes_per_sec", "ingress_budget_bytes_per_sec", "capacity_revision", "capacity_updated_by", "capacity_updated_at")

// queryNodeColumns matches the SELECT column order in queryNode, which also
// returns the node's stored WireGuard listen port.
var queryNodeColumns = append(append([]string{
	"id", "node_id", "cluster_id", "node_name", "node_type",
	"internal_ip", "external_ip", "wireguard_ip", "wireguard_public_key", "wireguard_listen_port",
	"region", "availability_zone", "latitude", "longitude",
	"cpu_cores", "memory_gb", "disk_gb",
	"last_heartbeat", "enrollment_origin", "applied_mesh_revision", "status", "created_at", "updated_at",
	"owner_tenant_id",
}, nodeSnapshotTestColumns...), "egress_budget_bytes_per_sec", "ingress_budget_bytes_per_sec", "capacity_revision", "capacity_updated_by", "capacity_updated_at", "platform_services")

func newNodeRow(id, nodeID, clusterID, nodeName, nodeType, externalIP string) []driver.Value {
	now := time.Now()
	return []driver.Value{
		id, nodeID, clusterID, nodeName, nodeType,
		"10.0.0.1",    // internal_ip
		externalIP,    // external_ip
		nil,           // wireguard_ip
		nil,           // wireguard_public_key
		nil,           // wireguard_listen_port
		nil,           // region
		nil,           // availability_zone
		nil,           // latitude
		nil,           // longitude
		nil,           // cpu_cores
		nil,           // memory_gb
		nil,           // disk_gb
		nil,           // last_heartbeat
		"gitops_seed", // enrollment_origin
		nil,           // applied_mesh_revision
		"active",      // status (matches the healthWhere SQL filter applied by tests)
		now,           // created_at
		now,           // updated_at
		"tenant-1",    // owner_tenant_id
		nil,           // snapshot_cpu_percent
		nil,           // snapshot_ram_used_bytes
		nil,           // snapshot_ram_total_bytes
		nil,           // snapshot_disk_used_bytes
		nil,           // snapshot_disk_total_bytes
		nil,           // snapshot_uptime_seconds
		nil,           // snapshot_at
		nil,           // egress_budget_bytes_per_sec
		nil,           // ingress_budget_bytes_per_sec
		nil,           // capacity_revision
		nil,           // capacity_updated_by
		nil,           // capacity_updated_at
	}
}

// candidateNodeColumns is the row of the single ListHealthyServiceNodes
// statement: the node columns plus whether that candidate is healthy.
var candidateNodeColumns = append(append([]string{}, nodeColumns...), "healthy")

func candidateRow(healthy bool, id, nodeID, clusterID, nodeName, nodeType, externalIP string) []driver.Value {
	return append(newNodeRow(id, nodeID, clusterID, nodeName, nodeType, externalIP), healthy)
}

func TestListHealthyNodesForDNS_ServiceAuthUsesAllActiveClusters(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	ctx := context.WithValue(serviceCtx(), ctxkeys.KeyAuthType, "service")
	svcType := "bridge"
	serviceScope := `(?s)WHERE n\.cluster_id IN \(\s*SELECT c\.cluster_id FROM quartermaster\.infrastructure_clusters c\s*WHERE c\.is_active = true\s*\).*AND s\.type = \$1`

	mock.ExpectQuery(serviceScope).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "node-1", "private-cluster", "node-1", "core", "1.2.3.4")...))

	resp, err := server.ListHealthyNodesForDNS(ctx, &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 node, got %d", len(resp.GetNodes()))
	}
	if got := resp.GetNodes()[0].GetClusterId(); got != "private-cluster" {
		t.Fatalf("expected private-cluster, got %s", got)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_PlatformOperatorUsesPublicTopology(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	svcType := "bridge"
	publicScope := `(?s)WHERE n\.cluster_id IN \(\s*SELECT c\.cluster_id FROM quartermaster\.infrastructure_clusters c\s*WHERE c\.public_topology = true AND c\.is_active = true\s*\).*AND s\.type = \$1`

	mock.ExpectQuery(publicScope).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "node-1", "platform-cluster", "node-1", "core", "1.2.3.4")...))

	operatorCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyPlatformOperator, true)
	resp, err := server.ListHealthyNodesForDNS(operatorCtx, &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 node, got %d", len(resp.GetNodes()))
	}
	if got := resp.GetNodes()[0].GetClusterId(); got != "platform-cluster" {
		t.Fatalf("expected platform-cluster, got %s", got)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_ServiceTypeReturnsMatchingNodes(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	svcType := "bridge"

	// One statement: candidates grouped per (node, n.cluster_id) with their health.
	mock.ExpectQuery(`(?s)WITH candidates AS \(\s*SELECT n\.id AS node_pk, n\.cluster_id AS cluster_key.*FROM quartermaster\.infrastructure_nodes n.*GROUP BY n\.id, n\.cluster_id.*oc\.owner_tenant_id::text.*LEFT JOIN quartermaster\.infrastructure_clusters oc ON oc\.cluster_id = cand\.cluster_key`).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "node-1", "cluster-1", "node-1", "core", "1.2.3.4")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 node, got %d", len(resp.GetNodes()))
	}
	if resp.GetNodes()[0].GetNodeId() != "node-1" {
		t.Fatalf("expected node-1, got %s", resp.GetNodes()[0].GetNodeId())
	}
	if resp.GetTotalNodes() != 1 {
		t.Fatalf("expected total_nodes=1, got %d", resp.GetTotalNodes())
	}
	if resp.GetHealthyNodes() != 1 {
		t.Fatalf("expected healthy_nodes=1, got %d", resp.GetHealthyNodes())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_TelemetryUsesVmauthInstances(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	publicType := "telemetry"
	lookupType := "vmauth"

	// Pin n.status='active' too: pool-assigned DNS must drop operator-offlined nodes,
	// matching the non-pool/physical paths.
	queryShape := `(?s)FROM quartermaster\.service_instances si.*JOIN quartermaster\.service_cluster_assignments sca ON sca\.service_instance_id = si\.id.*sca\.is_active = TRUE.*s\.type = \$1.*n\.status = 'active'`
	mock.ExpectQuery(`(?s)WITH candidates AS \(\s*SELECT n\.id AS node_pk, sca\.cluster_id AS cluster_key.*`+queryShape[4:]+`.*GROUP BY n\.id, sca\.cluster_id`).
		WithArgs(lookupType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "regional-eu-1", "media-eu-1", "regional-eu-1", "core", "1.2.3.4")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &publicType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected telemetry to resolve backing vmauth node, got %d", len(resp.GetNodes()))
	}
	if got := resp.GetNodes()[0].GetClusterId(); got != "media-eu-1" {
		t.Fatalf("telemetry DNS cluster_id = %q, want assigned media cluster", got)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_ServiceTypeExcludesOtherServices(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	svcType := "bridge"

	// Only the bridge node is a candidate (commodore-only node excluded by s.type filter)
	mock.ExpectQuery(`(?s)WITH candidates AS.*AND s\.type = \$1`).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "node-1", "cluster-1", "bridge-node", "core", "1.2.3.4")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 node (bridge only), got %d", len(resp.GetNodes()))
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_UnhealthyExcludedFromResultsButCountedInTotal(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	svcType := "bridge"

	// Two nodes have bridge instances: one healthy, one unhealthy.
	mock.ExpectQuery(`WITH candidates AS`).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).
			AddRow(candidateRow(true, "uuid-1", "node-1", "cluster-1", "healthy-bridge", "core", "1.2.3.4")...).
			AddRow(candidateRow(false, "uuid-2", "node-2", "cluster-1", "unhealthy-bridge", "core", "1.2.3.5")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetTotalNodes() != 2 {
		t.Fatalf("expected total_nodes=2, got %d", resp.GetTotalNodes())
	}
	if len(resp.GetUnhealthyNodes()) != 1 || resp.GetUnhealthyNodes()[0].GetNodeId() == resp.GetNodes()[0].GetNodeId() {
		t.Fatalf("expected the unhealthy node apart from the healthy one, got %v", resp.GetUnhealthyNodes())
	}
	if resp.GetHealthyNodes() != 1 {
		t.Fatalf("expected healthy_nodes=1, got %d", resp.GetHealthyNodes())
	}
	if len(resp.GetNodes()) != 1 || resp.GetNodes()[0].GetNodeId() != "node-1" {
		t.Fatalf("expected only the healthy node-1, got %#v", resp.GetNodes())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_CustomStaleThreshold(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	svcType := "bridge"

	// One candidate, not healthy under the strict 60s threshold.
	mock.ExpectQuery(`WITH candidates AS`).
		WithArgs(svcType, int32(60)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(false, "uuid-1", "node-1", "cluster-1", "node-1", "core", "1.2.3.4")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType:           &svcType,
		StaleThresholdSeconds: 60,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetTotalNodes() != 1 {
		t.Fatalf("expected total_nodes=1, got %d", resp.GetTotalNodes())
	}
	if resp.GetHealthyNodes() != 0 {
		t.Fatalf("expected healthy_nodes=0 with strict threshold, got %d", resp.GetHealthyNodes())
	}
	if len(resp.GetNodes()) != 0 {
		t.Fatalf("expected 0 returned nodes, got %d", len(resp.GetNodes()))
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestListHealthyNodesForDNS_EdgeAggregateUsesServiceInstancePath pins that
// aggregate `edge` resolves through the durable service_instances path (like the
// edge-* subtypes). Membership reads si.health_status, so a node Foghorn just
// marked unhealthy drops in seconds. The node_type='edge' guard keeps a stray
// non-edge instance from surfacing.
func TestListHealthyNodesForDNS_EdgeAggregateUsesServiceInstancePath(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	edgeSvc := "edge"

	// Service-instance shape: the si/services joins (edge nodes are the FROM
	// table, service_instances is JOINed), s.type=$1, and the defensive
	// node_type='edge' guard. Health gates on si.health_status, not
	// n.last_heartbeat.
	siEdgeShape := `JOIN quartermaster\.service_instances si.*JOIN quartermaster\.services s ON si\.service_id = s\.service_id.*s\.type = \$1.*n\.node_type = 'edge'`

	mock.ExpectQuery(`(?s)WITH candidates AS.*si\.health_status = 'healthy'.*`+siEdgeShape).
		WithArgs("edge", int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).
			AddRow(candidateRow(true, "uuid-1", "edge-1", "cluster-1", "edge-node-1", "edge", "1.2.3.4")...).
			AddRow(candidateRow(false, "uuid-2", "edge-2", "cluster-1", "edge-node-2", "edge", "1.2.3.5")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &edgeSvc,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetTotalNodes() != 2 {
		t.Fatalf("expected total_nodes=2, got %d", resp.GetTotalNodes())
	}
	if resp.GetHealthyNodes() != 1 {
		t.Fatalf("expected healthy_nodes=1, got %d", resp.GetHealthyNodes())
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 returned node, got %d", len(resp.GetNodes()))
	}
	if resp.GetNodes()[0].GetNodeType() != "edge" {
		t.Fatalf("expected node_type=edge, got %s", resp.GetNodes()[0].GetNodeType())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_EdgeSubtypeUsesServiceInstancePath(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	edgeEgress := "edge-egress"

	// edge-* subtypes are NOT pool-assigned services: an edge node's physical
	// cluster IS its logical media cluster, so service_instances.cluster_id is
	// authoritative. Routing therefore goes through the standard
	// listHealthyServiceNodes path (groups by node and its own cluster, no sca join).
	mock.ExpectQuery(`(?s)WITH candidates AS.*FROM quartermaster\.infrastructure_nodes n.*GROUP BY n\.id, n\.cluster_id`).
		WithArgs(edgeEgress, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "edge-1", "cluster-1", "edge-node-1", "edge", "5.6.7.8")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &edgeEgress,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 {
		t.Fatalf("expected 1 edge node with edge-egress capability, got %d", len(resp.GetNodes()))
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_FiltersByClusterID(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	serviceType := "edge-egress"
	clusterID := "cluster-1"

	mock.ExpectQuery(`(?s)WITH candidates AS.*n\.cluster_id = \$1.*s\.type = \$2`).
		WithArgs(clusterID, serviceType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "edge-1", clusterID, "edge-node-1", "edge", "5.6.7.8")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &serviceType,
		ClusterId:   &clusterID,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.GetNodes()) != 1 || resp.GetNodes()[0].GetClusterId() != clusterID {
		t.Fatalf("expected one node in %s, got %#v", clusterID, resp.GetNodes())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestReportAliveNodesUpsertsEdgeCapabilities pins event-driven edge
// membership ingestion: a healthy node always upserts the aggregate `edge` row
// (unconditional), plus the matching service_instances row for each edge-*
// capability that is set. Caps not set are not materialised; existing rows for
// caps flipped off get UPDATE'd to unhealthy (covered by a separate test).
func TestReportAliveNodesUpsertsEdgeCapabilities(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	// ensureServiceExists runs once per edge service type: aggregate `edge`
	// plus the four capability subtypes, each in its own tx.
	for range []string{"edge", "edge-ingest", "edge-egress", "edge-storage", "edge-processing"} {
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock\(hashtext\(\$1\)\)`).
			WithArgs(sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT service_id FROM quartermaster\.services WHERE service_id = \$1 OR name = \$1`).
			WithArgs(sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("edge-egress"))
		mock.ExpectCommit()
	}

	// Main tx: prior node read, node update, prior service_instances read, per-type upsert.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT node_id, cluster_id, COALESCE\(host\(external_ip\), ''\)\s+FROM quartermaster\.infrastructure_nodes\s+WHERE node_id = ANY\(\$1\)`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "ext_ip"}).
			AddRow("edge-eu-1", "cluster-eu", "203.0.113.10"))
	mock.ExpectQuery(`(?s)SELECT si\.node_id, svc\.type, si\.cluster_id, COALESCE\(si\.health_status, ''\).*FROM quartermaster\.service_instances si.*\(svc\.type = 'edge' OR svc\.type LIKE 'edge-%'\)`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "type", "cluster_id", "health"}))
	mock.ExpectExec(`(?s)UPDATE quartermaster\.infrastructure_nodes n.*FROM unnest`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), edgeHeartbeatRefreshAfterSeconds).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)UPDATE quartermaster\.infrastructure_clusters c.*c.health_status = 'unknown'.*n.node_id = ANY`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "tenant_id"}))
	// Healthy node: one statement carries the aggregate `edge` row plus one row
	// per set cap (ingest, egress). The two unset caps have no prior row, so
	// they get none.
	mock.ExpectExec(`(?s)INSERT INTO quartermaster\.service_instances.*FROM unnest.*n\.status = 'active'\s+AND n\.node_type = 'edge'.*FOR SHARE OF n\s+ON CONFLICT \(instance_id\) DO UPDATE.*updated_at = NOW\(\)\s+WHERE si\.node_id IS DISTINCT FROM EXCLUDED\.node_id.*si\.last_health_check <= NOW\(\) - \(\$3::int \* INTERVAL '1 second'\)\s*$`).
		WithArgs(`{"edge-eu-1","edge-eu-1","edge-eu-1"}`, `{"edge","edge-ingest","edge-egress"}`, int32(160)).
		WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()

	_, err = server.ReportAliveNodes(serviceCtx(), &quartermasterpb.ReportAliveNodesRequest{
		Nodes: []*quartermasterpb.NodeAliveness{{
			NodeId:     "edge-eu-1",
			IsHealthy:  true,
			ClusterId:  "cluster-eu",
			ExternalIp: "203.0.113.10",
			Capabilities: &quartermasterpb.EdgeCapabilities{
				Ingest: true,
				Egress: true,
			},
		}},
	})
	if err != nil {
		t.Fatalf("ReportAliveNodes returned error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestReportAliveNodesMarksDroppedCapUnhealthy verifies that when a cap that
// previously had a healthy row goes false, we UPDATE the row to unhealthy.
// Don't delete; don't INSERT a fresh unhealthy row that was never advertised.
func TestReportAliveNodesMarksDroppedCapUnhealthy(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	for range []string{"edge", "edge-ingest", "edge-egress", "edge-storage", "edge-processing"} {
		mock.ExpectBegin()
		mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WithArgs(sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT service_id FROM quartermaster\.services`).WithArgs(sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("edge-egress"))
		mock.ExpectCommit()
	}

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT node_id, cluster_id, COALESCE\(host\(external_ip\), ''\)\s+FROM quartermaster\.infrastructure_nodes`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "ext_ip"}).
			AddRow("edge-eu-1", "cluster-eu", "203.0.113.10"))
	// Prior state: edge-egress instance was healthy. Now cap is off (but the
	// node itself is still healthy, so aggregate `edge` stays a member).
	mock.ExpectQuery(`(?s)SELECT si\.node_id, svc\.type, si\.cluster_id, COALESCE\(si\.health_status, ''\)`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "type", "cluster_id", "health"}).
			AddRow("edge-eu-1", "edge-egress", "cluster-eu", "healthy"))
	mock.ExpectExec(`(?s)UPDATE quartermaster\.infrastructure_nodes n.*FROM unnest`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), edgeHeartbeatRefreshAfterSeconds).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// edge-egress cap is off + existing healthy row: UPDATE to unhealthy.
	mock.ExpectExec(`(?s)UPDATE quartermaster\.service_instances si\s+SET health_status = 'unhealthy'.*AND si\.health_status IS DISTINCT FROM 'unhealthy'`).
		WithArgs(`{"edge-eu-1"}`, `{"edge-egress"}`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// Aggregate `edge` is unconditional: upsert (healthy) for the live node.
	mock.ExpectExec(`(?s)INSERT INTO quartermaster\.service_instances.*ON CONFLICT \(instance_id\) DO UPDATE`).
		WithArgs(`{"edge-eu-1"}`, `{"edge"}`, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	_, err = server.ReportAliveNodes(serviceCtx(), &quartermasterpb.ReportAliveNodesRequest{
		Nodes: []*quartermasterpb.NodeAliveness{{
			NodeId:       "edge-eu-1",
			IsHealthy:    true,
			ClusterId:    "cluster-eu",
			ExternalIp:   "203.0.113.10",
			Capabilities: &quartermasterpb.EdgeCapabilities{}, // all caps off
		}},
	})
	if err != nil {
		t.Fatalf("ReportAliveNodes returned error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// Foghorn reports every second while edges change, so the edge service
// catalog rows are ensured once per process: each ensure is its own
// transaction holding an advisory lock, and repeating five of them per report
// serialized every report behind the catalog.
func TestReportAliveNodesEnsuresEdgeServicesOncePerProcess(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	report := &quartermasterpb.ReportAliveNodesRequest{Nodes: []*quartermasterpb.NodeAliveness{{
		NodeId: "edge-eu-1", IsHealthy: true, ClusterId: "cluster-eu", ExternalIp: "203.0.113.10",
		Capabilities: &quartermasterpb.EdgeCapabilities{},
	}}}
	expectReport := func(advisoryLocks int, failUpsert error) {
		for range advisoryLocks {
			mock.ExpectBegin()
			mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WithArgs(sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`SELECT service_id FROM quartermaster\.services`).WithArgs(sqlmock.AnyArg()).
				WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("edge"))
			mock.ExpectCommit()
		}
		mock.ExpectBegin()
		mock.ExpectQuery(`FROM quartermaster\.infrastructure_nodes\s+WHERE node_id = ANY\(\$1\)`).WithArgs(sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "ext_ip"}).AddRow("edge-eu-1", "cluster-eu", "203.0.113.10"))
		mock.ExpectQuery(`(?s)SELECT si\.node_id, svc\.type`).WithArgs(sqlmock.AnyArg()).
			WillReturnRows(sqlmock.NewRows([]string{"node_id", "type", "cluster_id", "health"}).
				AddRow("edge-eu-1", "edge", "cluster-eu", "healthy"))
		mock.ExpectExec(`(?s)UPDATE quartermaster\.infrastructure_nodes n.*FROM unnest`).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), edgeHeartbeatRefreshAfterSeconds).WillReturnResult(sqlmock.NewResult(0, 1))
		upsert := mock.ExpectExec(`(?s)INSERT INTO quartermaster\.service_instances.*ON CONFLICT \(instance_id\) DO UPDATE`).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg())
		if failUpsert != nil {
			upsert.WillReturnError(failUpsert)
			mock.ExpectRollback()
			return
		}
		upsert.WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectCommit()
	}

	expectReport(5, nil)
	expectReport(0, nil)
	// A timeout says nothing about the catalog: ensuring it again would use up
	// the next report's deadline too.
	expectReport(0, context.DeadlineExceeded)
	expectReport(0, nil)
	expectReport(0, &pq.Error{Code: "23503", Message: "insert or update violates foreign key constraint"})
	// A foreign key failure may mean a catalog row is missing, so the next
	// report ensures the types again.
	expectReport(5, nil)
	for i, wantErr := range []bool{false, false, true, false, true, false} {
		_, err := server.ReportAliveNodes(serviceCtx(), report)
		if (err != nil) != wantErr {
			t.Fatalf("report %d: err = %v, want error %v", i+1, err, wantErr)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestListHealthyNodesForDNS_PoolServiceUsesAssignmentClusterForDNS pins the
// generic assignment-aware path: foghorn / chandler / livepeer-gateway route
// through listHealthyAssignedServiceNodes. The returned cluster_id comes from
// sca.cluster_id (logical media cluster), not from si.cluster_id
// (physical/runtime cluster).
func TestListHealthyNodesForDNS_PoolServiceUsesAssignmentClusterForDNS(t *testing.T) {
	for _, svcType := range []string{"foghorn", "chandler", "livepeer-gateway"} {
		t.Run(svcType, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			if err != nil {
				t.Fatalf("failed to create sqlmock: %v", err)
			}
			defer func() { _ = db.Close() }()

			server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
			ctx := context.WithValue(serviceCtx(), ctxkeys.KeyAuthType, "service")
			// Pin n.status='active' too: pool-assigned DNS must drop operator-offlined nodes,
			// matching the non-pool/physical paths.
			queryShape := `(?s)FROM quartermaster\.service_instances si.*JOIN quartermaster\.service_cluster_assignments sca ON sca\.service_instance_id = si\.id.*sca\.is_active = TRUE.*s\.type = \$1.*n\.status = 'active'`

			mock.ExpectQuery(`(?s)WITH candidates AS \(\s*SELECT n\.id AS node_pk, sca\.cluster_id AS cluster_key.*`+queryShape[4:]+`.*GROUP BY n\.id, sca\.cluster_id.*oc\.cluster_id = cand\.cluster_key`).
				WithArgs(svcType, int32(300)).
				WillReturnRows(sqlmock.NewRows(candidateNodeColumns).
					AddRow(candidateRow(true, "uuid-1", "core-node-1", "media-central-primary", "core-node-1", "core", "1.2.3.4")...))

			svc := svcType
			resp, err := server.ListHealthyNodesForDNS(ctx, &quartermasterpb.ListHealthyNodesForDNSRequest{
				ServiceType: &svc,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(resp.GetNodes()) != 1 {
				t.Fatalf("expected 1 assigned %s node, got %d", svcType, len(resp.GetNodes()))
			}
			if got := resp.GetNodes()[0].GetClusterId(); got != "media-central-primary" {
				t.Fatalf("expected assigned cluster media-central-primary, got %s", got)
			}

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestListHealthyNodesForDNS_NoFilterReturnsAllHealthyNodes(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)

	// No service_type or node_type: returns all nodes with any healthy service instance
	mock.ExpectQuery(`WITH candidates AS`).
		WithArgs(int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).
			AddRow(candidateRow(true, "uuid-1", "node-1", "cluster-1", "node-1", "core", "1.2.3.4")...).
			AddRow(candidateRow(true, "uuid-2", "node-2", "cluster-1", "node-2", "edge", "5.6.7.8")...).
			AddRow(candidateRow(false, "uuid-3", "node-3", "cluster-1", "node-3", "core", "9.9.9.9")...))

	resp, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetTotalNodes() != 3 {
		t.Fatalf("expected total_nodes=3, got %d", resp.GetTotalNodes())
	}
	if resp.GetHealthyNodes() != 2 {
		t.Fatalf("expected healthy_nodes=2, got %d", resp.GetHealthyNodes())
	}
	if len(resp.GetNodes()) != 2 {
		t.Fatalf("expected 2 returned nodes, got %d", len(resp.GetNodes()))
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestListHealthyNodesForDNS_QueriesCastInetAddressesForAdvertiseHost(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		if strings.Contains(actualSQL, "external_ip <> ''") {
			return fmt.Errorf("query compares inet external_ip to empty string: %s", actualSQL)
		}
		if strings.Contains(actualSQL, "si.advertise_host = n.external_ip OR") || strings.Contains(actualSQL, "si.advertise_host = n.internal_ip)") {
			return fmt.Errorf("query compares advertise_host text directly to inet column: %s", actualSQL)
		}
		matched, matchErr := regexp.MatchString(expectedSQL, actualSQL)
		if matchErr != nil {
			return matchErr
		}
		if !matched {
			return fmt.Errorf("actual sql did not match %q: %s", expectedSQL, actualSQL)
		}
		return nil
	})))
	if err != nil {
		t.Fatalf("failed to create sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	server := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil)
	svcType := "bridge"

	mock.ExpectQuery(`(?s)si\.advertise_host = host\(n\.external_ip\).*si\.advertise_host = host\(n\.internal_ip\).*si\.advertise_host = host\(n\.wireguard_ip\)`).
		WithArgs(svcType, int32(300)).
		WillReturnRows(sqlmock.NewRows(candidateNodeColumns).AddRow(candidateRow(true, "uuid-1", "node-1", "cluster-1", "node-1", "core", "1.2.3.4")...))

	if _, err := server.ListHealthyNodesForDNS(serviceCtx(), &quartermasterpb.ListHealthyNodesForDNSRequest{
		ServiceType: &svcType,
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func newQueryNodeRow(id, nodeID, clusterID, nodeName, nodeType, externalIP string) []driver.Value {
	return append(newNodeRow(id, nodeID, clusterID, nodeName, nodeType, externalIP), "{}")
}
