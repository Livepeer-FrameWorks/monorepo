package control

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// enqueuedKeys matches the object-key array of a cleanup enqueue and records it.
type enqueuedKeys struct{ got *string }

func (m enqueuedKeys) Match(v driver.Value) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	*m.got = s
	return true
}

// A failed attempt whose uploads can no longer land is deleted and its staged and candidate objects are enqueued for
// the storage cleanup worker, in one transaction under the asset fence. A key that a live attempt or the active
// pointer still owns is never enqueued, even when a failed attempt names it.
func TestThumbnailRecoveryCollectsFailedAttemptsWithoutKeysOthersHold(t *testing.T) {
	prev := s3Client
	s3Client = &mockS3Client{descBucket: "bucket", descEndpoint: "https://s3", descRegion: "eu", descPrefix: "p"}
	t.Cleanup(func() { s3Client = prev })
	backend := localBackendFingerprint()
	settle := int64(failedThumbnailAttemptSettle.Seconds())

	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "token"}))
	mock.ExpectQuery(recoveryExpiredSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
	mock.ExpectQuery(recoverySupersededSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
	mock.ExpectQuery("WHERE a.status = 'failed'").WithArgs(settle, backend, int32(3)).
		WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "asset_key"}).
			AddRow("att-collides", "asset").AddRow("att-old", "asset").AddRow("att-gone", "asset"))
	mock.ExpectBegin()
	mock.ExpectQuery("pg_try_advisory_xact_lock").WithArgs(sqlmock.AnyArg(), "asset").
		WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectQuery("a.status <> 'failed'").WithArgs("asset").
		WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "version", "version_key", "file_name"}).
			AddRow("att-live", "tok-live", "thumbnails/asset/v/tok-live.2/poster.jpg", "poster.jpg").
			AddRow("att-inflight", "tok-inflight", "", "sprite.jpg"))
	mock.ExpectQuery("FROM foghorn.thumbnail_active_pointer").WithArgs("asset").
		WillReturnRows(sqlmock.NewRows([]string{"active_version", "active_token"}).AddRow("att-live", "tok-live"))
	// att-collides names the live token, the in-flight token's keys, a served key and another asset's object.
	mock.ExpectQuery("SELECT a.asset_key, COALESCE").WithArgs("att-collides").
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "version", "file_name"}).
			AddRow("asset", "tok-live", "poster.jpg").AddRow("asset", "tok-live", "sprite.jpg"))
	mock.ExpectQuery("SELECT version_key FROM foghorn.thumbnail_task_object").WithArgs("att-collides").
		WillReturnRows(sqlmock.NewRows([]string{"version_key"}).
			AddRow("thumbnails/asset/v/tok-inflight/sprite.jpg").AddRow("thumbnails/asset/poster.jpg").AddRow("thumbnails/other/v/x/poster.jpg"))
	mock.ExpectExec("DELETE FROM foghorn.thumbnail_task_assignment a").WithArgs("att-collides", "asset", settle, backend).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT a.asset_key, COALESCE").WithArgs("att-old").
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "version", "file_name"}).AddRow("asset", "tok-old", "poster.jpg"))
	mock.ExpectQuery("SELECT version_key FROM foghorn.thumbnail_task_object").WithArgs("att-old").
		WillReturnRows(sqlmock.NewRows([]string{"version_key"}).AddRow(""))
	mock.ExpectExec("DELETE FROM foghorn.thumbnail_task_assignment a").WithArgs("att-old", "asset", settle, backend).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// att-gone was settled elsewhere since the selection: the delete takes nothing, so none of its keys go.
	mock.ExpectQuery("SELECT a.asset_key, COALESCE").WithArgs("att-gone").
		WillReturnRows(sqlmock.NewRows([]string{"asset_key", "version", "file_name"}).AddRow("asset", "tok-gone", "poster.jpg"))
	mock.ExpectQuery("SELECT version_key FROM foghorn.thumbnail_task_object").WithArgs("att-gone").
		WillReturnRows(sqlmock.NewRows([]string{"version_key"}))
	mock.ExpectExec("DELETE FROM foghorn.thumbnail_task_assignment a").WithArgs("att-gone", "asset", settle, backend).
		WillReturnResult(sqlmock.NewResult(0, 0))
	var got string
	mock.ExpectExec("INSERT INTO foghorn.staging_cleanup_queue").WithArgs(backend, enqueuedKeys{&got}).
		WillReturnResult(sqlmock.NewResult(0, 5))
	mock.ExpectCommit()

	pass, err := RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the failed attempts were not collected: %v", err)
	}
	if pass.Discarded != 2 || !pass.Backlog {
		t.Fatalf("pass = %+v, want 2 discarded and a full selection reported", pass)
	}
	want := []string{
		ThumbnailStagingKey("asset", "att-collides", "poster.jpg"),
		ThumbnailStagingKey("asset", "att-collides", "sprite.jpg"),
		ThumbnailStagingKey("asset", "att-old", "poster.jpg"),
		ThumbnailVersionKey("asset", "tok-old", "poster.jpg"),
		ThumbnailVersionKey("asset", "tok-old.2", "poster.jpg"),
		ThumbnailVersionKey("asset", "tok-old.3", "poster.jpg"),
	}
	quoted := make([]string, len(want))
	for i, k := range want {
		quoted[i] = fmt.Sprintf("%q", k)
	}
	if wantArray := "{" + strings.Join(quoted, ",") + "}"; got != wantArray {
		t.Fatalf("enqueued %s\nwant     %s", got, wantArray)
	}
}

// Without a local store there is no backend to match, so nothing is selected.
func TestThumbnailRecoveryCollectsNoFailedAttemptsWithoutALocalStore(t *testing.T) {
	prev := s3Client
	s3Client = nil
	t.Cleanup(func() { s3Client = prev })
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "token"}))
	mock.ExpectQuery(recoveryExpiredSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
	mock.ExpectQuery(recoverySupersededSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
	if _, err := RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 3); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
