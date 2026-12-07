package quartermasterdb

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListInfrastructureNodesPageIncludesCapacityBudget(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT COUNT\(\*\)`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(`b.egress_budget_bytes_per_sec.*LEFT JOIN quartermaster.infrastructure_node_capacity b ON b.node_id = n.node_id`).
		WithArgs(1).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, _, err = New(db).ListInfrastructureNodesPage(context.Background(), NodeListFilter{Scope: NodeScopeService, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListHealthyServiceNodesIncludesCapacityBudget(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`b.egress_budget_bytes_per_sec.*LEFT JOIN quartermaster.infrastructure_node_capacity b ON b.node_id = n.node_id`).
		WithArgs(int32(300)).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, _, _, err = New(db).ListHealthyServiceNodes(context.Background(), HealthyNodeFilter{Scope: NodeScopeService, StaleThreshold: 300})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
