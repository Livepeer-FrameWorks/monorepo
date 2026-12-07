package jobs

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/DATA-DOG/go-sqlmock"
)

// Every retention pass also deletes edge update results past the history
// horizon, in batches.
func TestHistoryRetentionPurgesEdgeUpdateResults(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"PurgeEndedIngestSessions", "PurgeEndedPullIngestSessions", "PurgeTerminalProcessingJobs", "PurgeCompletedArtifactEvents"} {
		mock.ExpectExec("name: " + name + " ").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectExec("name: PurgeOldNodeUpdateResults ").
		WithArgs(int64(historyRetention.Seconds()), int32(historyPurgeBatch)).
		WillReturnResult(sqlmock.NewResult(0, 3))
	purged, err := purgeRetainedHistory(context.Background(), foghorndb.New(db))
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("retention pass: %v", err)
	}
	if purged.updateResults != 3 {
		t.Fatalf("purged %+v, want 3 update results", purged)
	}
}
