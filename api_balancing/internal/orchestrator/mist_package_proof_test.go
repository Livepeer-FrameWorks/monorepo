package orchestrator

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/control"

	"github.com/DATA-DOG/go-sqlmock"
)

// A replica of the release before the Mist package proof completes a Mist
// warm-up without it, so no new update starts while one is live.
func TestNewUpdatesWaitForAReplicaThatWarmsUpMistWithoutTheProof(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	prev := control.GetDB()
	control.SetDB(mockDB)
	t.Cleanup(func() {
		control.SetDB(prev)
		_ = mockDB.Close()
	})
	mock.ExpectQuery("CountLiveReplicasBelowUpdateFeatureLevel").
		WithArgs(sqlmock.AnyArg(), 5).
		WillReturnRows(sqlmock.NewRows([]string{"below"}).AddRow(1))
	wait, err := startsWait(context.Background(), "edge-1", "stable:v2")
	if err != nil || !wait {
		t.Fatalf("wait=%t err=%v; want new updates to wait for a replica below level 5", wait, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
