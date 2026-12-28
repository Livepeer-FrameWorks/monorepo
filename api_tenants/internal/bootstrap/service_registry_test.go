package bootstrap

import (
	"context"
	"regexp"
	"testing"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

func TestEnsureServiceCatalogRepairsExistingTypeDrift(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	entry := ServiceRegistryEntry{
		ServiceName: "vmauth",
		Type:        "vmauth",
	}

	mock.ExpectQuery(regexp.QuoteMeta("FROM quartermaster.services WHERE service_id = ANY($1::text[]) OR name = ANY($1::text[])")).
		WithArgs(pq.Array([]string{"vmauth"})).
		WillReturnRows(sqlmock.NewRows([]string{"service_id", "name"}).AddRow("vmauth", "vmauth"))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.services")).
		WithArgs(pq.Array([]string{"vmauth"}), pq.Array([]string{"vmauth"}), pq.Array([]string{"control"}), pq.Array([]string{"vmauth"}), pq.Array([]string{"http"})).
		WillReturnResult(sqlmock.NewResult(0, 1))

	serviceIDs, err := ensureServiceCatalog(context.Background(), quartermasterdb.New(db), []ServiceRegistryEntry{entry})
	if err != nil {
		t.Fatalf("ensureServiceCatalog: %v", err)
	}
	if len(serviceIDs) != 1 || serviceIDs["vmauth"] != "vmauth" {
		t.Fatalf("service IDs = %v, want vmauth", serviceIDs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// A manifest can still name a node after an operator evicts it. Applying the
// manifest leaves the node's instances offline and creates none.
func TestReconcileServiceRegistryLeavesTerminalNodeAlone(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery("FROM quartermaster.services").WillReturnRows(sqlmock.NewRows([]string{"service_id", "name"}).AddRow("vmauth", "vmauth"))
	mock.ExpectExec("UPDATE quartermaster.services").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)AS terminal.*FROM quartermaster\.infrastructure_nodes.*FOR SHARE`).WithArgs(pq.Array([]string{"node-1"})).
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "cluster_id", "wireguard_ip", "terminal"}).AddRow("node-1", "cluster-1", "", true))
	mock.ExpectQuery("FROM quartermaster.service_instances").WillReturnRows(sqlmock.NewRows([]string{"id", "service_id", "cluster_id", "node_id",
		"protocol", "port", "advertise_host", "health_endpoint", "metadata", "registry_owner", "status"}))
	result, err := ReconcileServiceRegistry(context.Background(), db, []ServiceRegistryEntry{{
		ServiceName: "vmauth", Type: "vmauth", ClusterID: "cluster-1", NodeID: "node-1", Port: 8427,
	}})
	if err != nil {
		t.Fatalf("ReconcileServiceRegistry: %v", err)
	}
	if len(result.Noop) != 1 || len(result.Created)+len(result.Updated) != 0 {
		t.Fatalf("result = %+v, want one noop", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
