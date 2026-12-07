package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	recoveryPublishingSelect = "WHERE status = 'publishing'"
	recoveryExpiredSelect    = "SELECT attempt_id FROM foghorn.thumbnail_task_assignment WHERE status IN"
	recoverySupersededSelect = "SELECT a.attempt_id FROM foghorn.thumbnail_task_assignment"
	recoveryRowBackoff       = "UPDATE foghorn.thumbnail_task_assignment\\s+SET recovery_attempts = recovery_attempts \\+ 1"
)

// A selection that fails is reported with its phase, and the later phases
// still run.
func TestThumbnailRecoveryErrorNamesTheFailedDatabasePhase(t *testing.T) {
	for _, phase := range []string{"publishing", "expired", "superseded"} {
		t.Run(phase, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			publishing := mock.ExpectQuery(recoveryPublishingSelect)
			if phase == "publishing" {
				publishing.WillReturnError(context.DeadlineExceeded)
			} else {
				publishing.WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "token"}))
			}
			expired := mock.ExpectQuery(recoveryExpiredSelect)
			if phase == "expired" {
				expired.WillReturnError(context.DeadlineExceeded)
			} else {
				expired.WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
			}
			superseded := mock.ExpectQuery(recoverySupersededSelect)
			if phase == "superseded" {
				superseded.WillReturnError(context.DeadlineExceeded)
			} else {
				superseded.WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
			}
			_, _, _, err = RecoverStuckThumbnailAttempts(t.Context(), db, time.Now(), 18)
			var detail *ThumbnailRecoveryError
			if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &detail) || detail.Phase != phase || detail.Operation != "select" || detail.Elapsed <= 0 {
				t.Fatalf("database phase/cause lost: detail=%+v err=%v", detail, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A row that cannot be settled is reported with its phase and attempt, backed
// off so the next pass leaves it out, and the pass goes on.
func TestThumbnailRecoveryErrorNamesTheFailedSettlementPhase(t *testing.T) {
	for _, phase := range []string{"publishing", "expired", "superseded"} {
		t.Run(phase, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows := map[string]*sqlmock.Rows{
				"publishing": sqlmock.NewRows([]string{"attempt_id", "token"}),
				"expired":    sqlmock.NewRows([]string{"attempt_id"}),
				"superseded": sqlmock.NewRows([]string{"attempt_id"}),
			}
			if phase == "publishing" {
				rows[phase].AddRow("attempt", "token")
			} else {
				rows[phase].AddRow("attempt")
			}
			for _, step := range []struct{ name, query string }{
				{"publishing", recoveryPublishingSelect}, {"expired", recoveryExpiredSelect}, {"superseded", recoverySupersededSelect},
			} {
				mock.ExpectQuery(step.query).WillReturnRows(rows[step.name])
				if step.name == phase {
					mock.ExpectBegin().WillReturnError(errors.New("connection reset"))
					mock.ExpectExec(recoveryRowBackoff).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "attempt").WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			_, _, _, err = RecoverStuckThumbnailAttempts(t.Context(), db, time.Now(), 18)
			var detail *ThumbnailRecoveryError
			if err == nil || !errors.As(err, &detail) || detail.Phase != phase || detail.Operation != "settle" || detail.AttemptID != "attempt" {
				t.Fatalf("settlement phase/cause lost: detail=%+v err=%v", detail, err)
			}
			if checkErr := mock.ExpectationsWereMet(); checkErr != nil {
				t.Fatal(checkErr)
			}
		})
	}
}

// Every row of a phase is tried even when the ones before it fail.
func TestThumbnailRecoveryContinuesPastAFailingRow(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "token"}))
	mock.ExpectQuery(recoveryExpiredSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}).AddRow("first").AddRow("second"))
	for _, id := range []string{"first", "second"} {
		mock.ExpectBegin().WillReturnError(errors.New("connection reset"))
		mock.ExpectExec(recoveryRowBackoff).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), id).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectQuery(recoverySupersededSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}))
	_, _, _, err = RecoverStuckThumbnailAttempts(t.Context(), db, time.Now(), 18)
	reported := map[string]bool{}
	for _, joined := range err.(interface{ Unwrap() []error }).Unwrap() {
		var detail *ThumbnailRecoveryError
		if errors.As(joined, &detail) {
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

// A pass whose context ends stops at once and backs nothing off: the error
// says nothing about the row.
func TestThumbnailRecoveryStopsWhenItsContextEnds(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	mock.ExpectQuery(recoveryPublishingSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id", "token"}))
	mock.ExpectQuery(recoveryExpiredSelect).WillReturnRows(sqlmock.NewRows([]string{"attempt_id"}).AddRow("first").AddRow("second"))
	mock.ExpectBegin().WillDelayFor(time.Second)
	_, _, _, err = RecoverStuckThumbnailAttempts(ctx, db, time.Now(), 18)
	if err == nil || strings.Contains(err.Error(), "second") {
		t.Fatalf("ended pass = %v, want it stopped at the first row", err)
	}
	if checkErr := mock.ExpectationsWereMet(); checkErr != nil {
		t.Fatal(checkErr)
	}
}
