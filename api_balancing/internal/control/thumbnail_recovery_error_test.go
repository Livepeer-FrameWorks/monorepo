package control

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	recoveryPublishingSelect = "name: ListPublishingThumbnailAttempts"
	recoveryRowBackoff       = "UPDATE foghorn.thumbnail_task_assignment\\s+SET recovery_attempts = recovery_attempts \\+ 1"
)

// recoveryCleanupSteps are the bulk statements of a pass in order, each with the query that names its first row.
var recoveryCleanupSteps = []struct{ phase, settle, oldest string }{
	{"expired", "name: FailExpiredThumbnailAttempts", "name: ListExpiredThumbnailAttemptIDs"},
	{"superseded", "name: CollectSupersededThumbnailAttempts", "name: ListSupersededThumbnailAttemptIDs"},
	{"failed", "name: CollectFailedThumbnailAttempts", "name: ListCollectableFailedThumbnailAttempts"},
}

func useLocalThumbnailStore(t *testing.T) {
	t.Helper()
	prev := s3Client
	s3Client = &mockS3Client{descBucket: "bucket", descEndpoint: "https://s3", descRegion: "eu", descPrefix: "p"}
	t.Cleanup(func() { s3Client = prev })
}

func settledCount(n int) *sqlmock.Rows { return sqlmock.NewRows([]string{"count"}).AddRow(n) }

func noPublishing() *sqlmock.Rows { return sqlmock.NewRows([]string{"attempt_id", "token"}) }

// A statement that fails while no attempt is due is reported with its phase, and the later phases still run.
func TestThumbnailRecoveryErrorNamesTheFailedDatabasePhase(t *testing.T) {
	useLocalThumbnailStore(t)
	for _, phase := range []string{"expired", "superseded", "failed", "publishing"} {
		t.Run(phase, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			for _, step := range recoveryCleanupSteps {
				if step.phase == phase {
					mock.ExpectQuery(step.settle).WillReturnError(context.DeadlineExceeded)
					mock.ExpectQuery(step.oldest).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
				} else {
					mock.ExpectQuery(step.settle).WillReturnRows(settledCount(0))
				}
			}
			operation := "settle"
			if phase == "publishing" {
				operation = "select"
				mock.ExpectQuery(recoveryPublishingSelect).WillReturnError(context.DeadlineExceeded)
			} else {
				mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(noPublishing())
			}
			_, err = RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 1)
			var detail *ThumbnailRecoveryError
			if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &detail) || detail.Phase != phase || detail.Operation != operation || detail.Elapsed <= 0 {
				t.Fatalf("database phase/cause lost: detail=%+v err=%v", detail, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A batch that fails is halved down to the attempt that cannot be settled. That attempt is reported with its phase and
// backed off, and the rest of the batch is settled in the same pass.
func TestThumbnailRecoveryIsolatesTheAttemptThatCannotBeSettled(t *testing.T) {
	useLocalThumbnailStore(t)
	refused := errors.New("refused")
	for _, phase := range recoveryCleanupSteps {
		t.Run(phase.phase, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			for _, step := range recoveryCleanupSteps {
				if step.phase != phase.phase {
					mock.ExpectQuery(step.settle).WillReturnRows(settledCount(0))
					continue
				}
				for range 3 { // batches of 4, 2 and 1
					mock.ExpectQuery(step.settle).WillReturnError(refused)
				}
				mock.ExpectQuery(step.oldest).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}).AddRow("attempt"))
				mock.ExpectExec(recoveryRowBackoff).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "attempt").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectQuery(step.settle).WillReturnRows(settledCount(3))
			}
			mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(noPublishing())
			pass, err := RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 4)
			joined, ok := err.(interface{ Unwrap() []error })
			if !ok || len(joined.Unwrap()) != 1 {
				t.Fatalf("pass error = %v, want exactly the failing attempt", err)
			}
			var detail *ThumbnailRecoveryError
			if !errors.As(err, &detail) || detail.Phase != phase.phase || detail.Operation != "settle" || detail.AttemptID != "attempt" || !errors.Is(err, refused) {
				t.Fatalf("settlement phase/cause lost: detail=%+v err=%v", detail, err)
			}
			if pass.Failed+pass.Collected+pass.Discarded != 3 {
				t.Fatalf("pass = %+v, want the other 3 attempts settled", pass)
			}
			if checkErr := mock.ExpectationsWereMet(); checkErr != nil {
				t.Fatal(checkErr)
			}
		})
	}
}

// Every publishing attempt is tried even when the ones before it fail, and each failure is backed off.
func TestThumbnailRecoveryContinuesPastAFailingRow(t *testing.T) {
	useLocalThumbnailStore(t)
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, step := range recoveryCleanupSteps {
		mock.ExpectQuery(step.settle).WillReturnRows(settledCount(0))
	}
	mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(noPublishing().AddRow("first", "token").AddRow("second", "token"))
	for _, id := range []string{"first", "second"} {
		mock.ExpectBegin().WillReturnError(errors.New("connection reset"))
		mock.ExpectExec(recoveryRowBackoff).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	_, err = RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 18)
	reported := map[string]bool{}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("pass error = %v, want both failing rows", err)
	}
	for _, one := range joined.Unwrap() {
		var detail *ThumbnailRecoveryError
		if errors.As(one, &detail) && detail.Phase == "publishing" {
			reported[detail.AttemptID] = true
		}
	}
	if !reported["first"] || !reported["second"] {
		t.Fatalf("reported attempts = %v, want both failing rows", reported)
	}
	if checkErr := mock.ExpectationsWereMet(); checkErr != nil {
		t.Fatal(checkErr)
	}
}

// A pass whose time budget ends stops at once, reports that work is left, backs nothing off and is not an error,
// whichever phase it is in. What failed before the budget ended is still reported.
func TestThumbnailRecoveryLeavesTheRestWhenItsBudgetEnds(t *testing.T) {
	useLocalThumbnailStore(t)
	for name, tc := range map[string]struct {
		expect  func(sqlmock.Sqlmock)
		wantErr bool
	}{
		"bulk statement": {expect: func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(recoveryCleanupSteps[0].settle).WillReturnRows(settledCount(0))
			mock.ExpectQuery(recoveryCleanupSteps[1].settle).WillDelayFor(time.Second).WillReturnRows(settledCount(0))
		}},
		"re-drive": {expect: func(mock sqlmock.Sqlmock) {
			for _, step := range recoveryCleanupSteps {
				mock.ExpectQuery(step.settle).WillReturnRows(settledCount(0))
			}
			mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(noPublishing().AddRow("first", "token").AddRow("second", "token"))
			mock.ExpectBegin().WillDelayFor(time.Second)
		}},
		"after a real error": {wantErr: true, expect: func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(recoveryCleanupSteps[0].settle).WillReturnError(errors.New("refused"))
			mock.ExpectQuery(recoveryCleanupSteps[0].settle).WillDelayFor(time.Second).WillReturnRows(settledCount(0))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			tc.expect(mock)
			pass, err := RecoverStuckThumbnailAttemptsPass(ctx, conn, time.Now(), 18)
			if (err != nil) != tc.wantErr || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ended pass = %v, want an error only for what failed before the end", err)
			}
			if !pass.Backlog {
				t.Fatal("an ended pass must report that work is left")
			}
			if checkErr := mock.ExpectationsWereMet(); checkErr != nil {
				t.Fatal(checkErr)
			}
		})
	}
}

// Without a local store there is no backend to attribute objects to, so nothing is settled.
func TestThumbnailRecoverySettlesNothingWithoutALocalStore(t *testing.T) {
	prev := s3Client
	s3Client = nil
	t.Cleanup(func() { s3Client = prev })
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mock.ExpectQuery(recoveryPublishingSelect).WithArgs([]driver.Value{int64(3)}...).WillReturnRows(noPublishing())
	if _, err := RecoverStuckThumbnailAttemptsPass(t.Context(), conn, time.Now(), 3); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A cell without a local store can still purge an asset that has no attempts, and refuses one whose objects it could
// not attribute.
func TestDeleteThumbnailControlRowsWithoutALocalStore(t *testing.T) {
	prev := s3Client
	s3Client = nil
	t.Cleanup(func() { s3Client = prev })
	for _, owns := range []bool{false, true} {
		conn, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectBegin()
		mock.ExpectExec("pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery("name: AssetHasThumbnailAttempts").WithArgs("tenant", "asset").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(owns))
		if owns {
			mock.ExpectRollback()
		} else {
			mock.ExpectCommit()
		}
		if err := DeleteThumbnailControlRows(t.Context(), conn, "tenant", "asset"); (err != nil) != owns {
			t.Errorf("asset with attempts=%v: err=%v", owns, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = conn.Close()
	}
}
