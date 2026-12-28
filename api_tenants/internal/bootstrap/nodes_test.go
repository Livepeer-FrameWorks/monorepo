package bootstrap

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
)

var bootstrapNodeColumns = []string{
	"node_id", "node_name", "node_type", "cluster_id", "external_ip", "wireguard_ip",
	"wireguard_public_key", "wireguard_listen_port", "enrollment_origin", "latitude", "longitude",
}

type fakeGeoLookup struct {
	data *geoip.GeoData
}

func (f fakeGeoLookup) Lookup(string) *geoip.GeoData {
	return f.data
}

func TestReconcileNodesInsertsGeoCoordinates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	node := Node{
		ID:         "central-eu-1",
		ClusterID:  "core-central-primary",
		Type:       "core",
		ExternalIP: "203.0.113.10",
		WireGuard: NodeWireGuard{
			IP:        "10.88.0.10",
			PublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			Port:      51820,
		},
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM quartermaster.infrastructure_nodes")).
		WithArgs(pq.Array([]string{node.ID})).
		WillReturnRows(sqlmock.NewRows(bootstrapNodeColumns))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO quartermaster.infrastructure_nodes")).
		WithArgs(
			pq.Array([]string{node.ID}), pq.Array([]string{node.ClusterID}), pq.Array([]string{node.ID}), pq.Array([]string{node.Type}),
			pq.Array([]string{node.ExternalIP}), pq.Array([]string{node.WireGuard.IP}), pq.Array([]string{node.WireGuard.PublicKey}), pq.Array([]int32{int32(node.WireGuard.Port)}),
			sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	res, err := ReconcileNodesWithOptions(context.Background(), db, []Node{node}, NodeOptions{
		GeoIPReader: fakeGeoLookup{data: &geoip.GeoData{Latitude: 52.37, Longitude: 4.89}},
	})
	if err != nil {
		t.Fatalf("ReconcileNodesWithOptions: %v", err)
	}
	if len(res.Created) != 1 || res.Created[0] != node.ID {
		t.Fatalf("created = %+v, want [%s]", res.Created, node.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestReconcileNodesBackfillsMissingGeoCoordinates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	node := Node{
		ID:         "central-eu-1",
		ClusterID:  "core-central-primary",
		Type:       "core",
		ExternalIP: "203.0.113.10",
		WireGuard: NodeWireGuard{
			IP:        "10.88.0.10",
			PublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			Port:      51820,
		},
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM quartermaster.infrastructure_nodes")).
		WithArgs(pq.Array([]string{node.ID})).
		WillReturnRows(sqlmock.NewRows(bootstrapNodeColumns).AddRow(node.ID, node.ID, node.Type, node.ClusterID, node.ExternalIP, node.WireGuard.IP, node.WireGuard.PublicKey, node.WireGuard.Port, "gitops_seed", nil, nil))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.infrastructure_nodes")).
		WithArgs(
			pq.Array([]string{node.ID}), pq.Array([]string{node.ID}), pq.Array([]string{node.Type}), pq.Array([]int32{int32(node.WireGuard.Port)}),
			sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	res, err := ReconcileNodesWithOptions(context.Background(), db, []Node{node}, NodeOptions{
		GeoIPReader: fakeGeoLookup{data: &geoip.GeoData{Latitude: 52.37, Longitude: 4.89}},
	})
	if err != nil {
		t.Fatalf("ReconcileNodesWithOptions: %v", err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != node.ID {
		t.Fatalf("updated = %+v, want [%s]", res.Updated, node.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestReconcileNodesMovesGitOpsOwnedCluster(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	node := Node{
		ID:         "regional-eu-1",
		ClusterID:  "regional-eu-primary",
		Type:       "core",
		ExternalIP: "203.0.113.10",
		WireGuard: NodeWireGuard{
			IP:        "10.88.0.10",
			PublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			Port:      51820,
		},
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM quartermaster.infrastructure_nodes")).
		WithArgs(pq.Array([]string{node.ID})).
		WillReturnRows(sqlmock.NewRows(bootstrapNodeColumns).AddRow(node.ID, node.ID, node.Type, "core-central-primary", node.ExternalIP, node.WireGuard.IP, node.WireGuard.PublicKey, node.WireGuard.Port, "gitops_seed", nil, nil))
	mock.ExpectExec(regexp.QuoteMeta("SET CONSTRAINTS quartermaster.fk_qm_service_instances_node_cluster, quartermaster.fk_qm_ingress_sites_node_cluster DEFERRED")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.service_instances")).
		WithArgs(pq.Array([]string{node.ID}), pq.Array([]string{node.ClusterID}), pq.Array([]string{"core-central-primary"})).
		WillReturnResult(sqlmock.NewResult(0, 6))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.ingress_sites")).
		WithArgs(pq.Array([]string{node.ID}), pq.Array([]string{node.ClusterID}), pq.Array([]string{"core-central-primary"})).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.tls_bundles")).
		WithArgs(pq.Array([]string{node.ID}), pq.Array([]string{node.ClusterID}), pq.Array([]string{"core-central-primary"})).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.infrastructure_nodes")).
		WithArgs(pq.Array([]string{node.ID}), pq.Array([]string{node.ClusterID}), pq.Array([]string{"core-central-primary"})).
		WillReturnResult(sqlmock.NewResult(0, 1))

	res, err := ReconcileNodesWithOptions(context.Background(), db, []Node{node}, NodeOptions{})
	if err != nil {
		t.Fatalf("ReconcileNodesWithOptions: %v", err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != node.ID {
		t.Fatalf("updated = %+v, want [%s]", res.Updated, node.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestReconcileNodesRejectsRuntimeClusterMove(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	node := Node{
		ID:         "regional-eu-1",
		ClusterID:  "regional-eu-primary",
		Type:       "core",
		ExternalIP: "203.0.113.10",
		WireGuard: NodeWireGuard{
			IP:        "10.88.0.10",
			PublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			Port:      51820,
		},
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM quartermaster.infrastructure_nodes")).
		WithArgs(pq.Array([]string{node.ID})).
		WillReturnRows(sqlmock.NewRows(bootstrapNodeColumns).AddRow(node.ID, node.ID, node.Type, "core-central-primary", node.ExternalIP, node.WireGuard.IP, node.WireGuard.PublicKey, node.WireGuard.Port, "runtime_enrolled", nil, nil))

	_, err = ReconcileNodesWithOptions(context.Background(), db, []Node{node}, NodeOptions{})
	if err == nil {
		t.Fatal("ReconcileNodesWithOptions succeeded, want cluster drift error")
	}
	if !strings.Contains(err.Error(), `enrollment_origin="runtime_enrolled"`) {
		t.Fatalf("error = %v, want runtime enrollment origin", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestSameHostIPTreatsHostPrefixAsSameAddress(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"91.99.236.223/32", "91.99.236.223", true},
		{"2a01:7c8:aaca:2ec::1/128", "2a01:7c8:aaca:2ec::1", true},
		{"10.88.156.88/32", "10.88.156.88/32", true},
		{"91.99.236.223/31", "91.99.236.223", false},
		{"91.99.236.223", "91.99.236.224", false},
		{"not-an-ip", "not-an-ip", true},
		{"not-an-ip", "91.99.236.223", false},
	}
	for _, tc := range cases {
		if got := sameHostIP(tc.a, tc.b); got != tc.want {
			t.Fatalf("sameHostIP(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
