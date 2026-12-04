package quartermasterdb

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListReleaseTargetsCreatesMissingSelfHostedDefaults(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec(`INSERT INTO quartermaster\.cluster_release_targets[\s\S]*SELECT cluster\.cluster_id, 'stable', NULL, '\{\}'::jsonb, false[\s\S]*cluster\.deployment_model = 'self-hosted'[\s\S]*target\.cluster_id IS NULL[\s\S]*ON CONFLICT \(cluster_id\) DO NOTHING`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT cluster_id, channel, COALESCE\(target_version, ''\)`).
		WillReturnRows(sqlmock.NewRows([]string{"cluster_id", "channel", "target_version", "rollout_plan", "paused", "updated_at"}))
	if _, err := New(db).ListClusterReleaseTargets(context.Background(), ClusterReleaseTargetFilter{}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
