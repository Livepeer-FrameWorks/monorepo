package bootstrap

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestEnsureServiceCatalogRowRepairsExistingTypeDrift(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	entry := ServiceRegistryEntry{
		ServiceName: "vmauth",
		Type:        "vmauth",
	}

	mock.ExpectQuery(regexp.QuoteMeta("SELECT service_id FROM quartermaster.services WHERE service_id = $1 OR name = $1")).
		WithArgs("vmauth").
		WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("vmauth"))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE quartermaster.services")).
		WithArgs("vmauth", "vmauth", "control", "vmauth", "http").
		WillReturnResult(sqlmock.NewResult(0, 1))

	serviceID, err := ensureServiceCatalogRow(context.Background(), db, entry)
	if err != nil {
		t.Fatalf("ensureServiceCatalogRow: %v", err)
	}
	if serviceID != "vmauth" {
		t.Fatalf("serviceID = %q, want vmauth", serviceID)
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
	mock.ExpectQuery("FROM quartermaster.services").WillReturnRows(sqlmock.NewRows([]string{"service_id"}).AddRow("vmauth"))
	mock.ExpectExec("UPDATE quartermaster.services").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)AS terminal.*FROM quartermaster\.infrastructure_nodes.*FOR SHARE`).WithArgs("node-1").
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "wireguard_ip", "terminal"}).AddRow("cluster-1", "", true))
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
