package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A control-cell move holds a tenant-private cluster's edge updates and lifts
// the hold; only a service or platform operator may, and only for an active
// tenant-private cluster.
func TestHoldClusterEdgeUpdates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := NewQuartermasterServer(db, logrus.New(), nil, nil, nil, nil, nil)

	until := time.Now().Add(10 * time.Minute)
	mock.ExpectQuery(`edge_update_hold_until`).WithArgs("private-eu", true, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"edge_update_hold_until"}).AddRow(until))
	resp, err := server.HoldClusterEdgeUpdates(controlCellServiceCtx(), &quartermasterpb.HoldClusterEdgeUpdatesRequest{ClusterId: " private-eu ", Hold: true})
	if err != nil || !resp.GetHoldUntil().AsTime().Equal(until) {
		t.Fatalf("hold: resp %v, err %v", resp, err)
	}
	mock.ExpectQuery(`edge_update_hold_until`).WithArgs("private-eu", false, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"edge_update_hold_until"}).AddRow(nil))
	if resp, err := server.HoldClusterEdgeUpdates(controlCellServiceCtx(), &quartermasterpb.HoldClusterEdgeUpdatesRequest{ClusterId: "private-eu"}); err != nil || resp.GetHoldUntil() != nil {
		t.Fatalf("lift: resp %v, err %v", resp, err)
	}
	mock.ExpectQuery(`edge_update_hold_until`).WillReturnError(sql.ErrNoRows)
	if _, err := server.HoldClusterEdgeUpdates(controlCellServiceCtx(), &quartermasterpb.HoldClusterEdgeUpdatesRequest{ClusterId: "platform-eu", Hold: true}); status.Code(err) != codes.NotFound {
		t.Fatalf("other cluster: err %v, want NotFound", err)
	}
	if _, err := server.HoldClusterEdgeUpdates(controlCellServiceCtx(), &quartermasterpb.HoldClusterEdgeUpdatesRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no cluster: err %v, want InvalidArgument", err)
	}
	if _, err := server.HoldClusterEdgeUpdates(context.Background(), &quartermasterpb.HoldClusterEdgeUpdatesRequest{ClusterId: "private-eu", Hold: true}); status.Code(err) == codes.OK {
		t.Fatal("a caller without service or operator authority held a cluster's updates")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
