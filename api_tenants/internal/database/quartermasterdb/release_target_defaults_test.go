package quartermasterdb

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListReleaseTargetsUsesReadOnlyConnection(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT t\.cluster_id, t\.channel, COALESCE\(t\.target_version, ''\)`).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "channel", "target_version", "rollout_plan", "paused", "updated_at", "switching"}))
	if _, err := New(db).ListClusterReleaseTargets(context.Background(), ClusterReleaseTargetFilter{}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The list carries whether the cluster's control is moving to another cell.
func TestListReleaseTargetsShowsAControlCellSwitch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(`reassignment_state = 'switching'`).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "channel", "target_version", "rollout_plan", "paused", "updated_at", "switching"}).
			AddRow("moving", "stable", "v2", "{}", false, time.Now(), true))
	rows, err := New(db).ListClusterReleaseTargets(context.Background(), ClusterReleaseTargetFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].ControlCellSwitching {
		t.Fatalf("rows %+v, want the moving cluster switching", rows)
	}
}
