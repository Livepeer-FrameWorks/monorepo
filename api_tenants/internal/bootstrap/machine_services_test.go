package bootstrap

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

func TestReconcileMachineServicesStoresTheListOfEveryNode(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectExec("UPDATE quartermaster.infrastructure_nodes").
		WithArgs(pq.Array([]string{"commodore", "privateer"}), "core-1").WillReturnResult(sqlmock.NewResult(0, 1))
	// A node the file has no list for loses the one it had.
	mock.ExpectExec("UPDATE quartermaster.infrastructure_nodes").
		WithArgs(pq.Array([]string{}), "core-2").WillReturnResult(sqlmock.NewResult(0, 0))

	res, err := ReconcileMachineServices(context.Background(), db, []Node{{ID: "core-1"}, {ID: "core-2"}},
		[]MachineServices{{NodeID: "core-1", Services: []string{"privateer", "commodore", "privateer"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 || res.Updated[0] != "core-1" || len(res.Noop) != 1 || res.Noop[0] != "core-2" {
		t.Fatalf("result = %+v", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRejectsMachineServicesWithoutTheirNode(t *testing.T) {
	qm := validCheckFixture()
	node := qm.Nodes[0].ID
	qm.MachineServices = []MachineServices{{NodeID: node, Services: []string{"commodore"}}}
	if err := Check(qm); err != nil {
		t.Fatal(err)
	}
	qm.MachineServices = append(qm.MachineServices, MachineServices{NodeID: node})
	if err := Check(qm); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("a second list for one node: %v", err)
	}
	qm.MachineServices = []MachineServices{{NodeID: "unknown-1"}}
	if err := Check(qm); err == nil || !strings.Contains(err.Error(), "unknown-1") {
		t.Fatalf("a list for an unknown node: %v", err)
	}
}
