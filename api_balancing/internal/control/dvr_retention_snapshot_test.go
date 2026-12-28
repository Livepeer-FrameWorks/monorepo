package control

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// A snapshot that cannot be read is not "keep forever": the recording stays
// 'finalizing' and is settled again with the value it was started with.
func TestReadPersistedRetentionDaysReportsAFailedRead(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := db
	db = mockDB
	t.Cleanup(func() { db = previous; _ = mockDB.Close() })

	mock.ExpectQuery("GetDVRRetentionDays").WithArgs("recording").WillReturnError(errors.New("read failed"))
	if days, err := readPersistedRetentionDays(t.Context(), "recording"); err == nil {
		t.Fatalf("failed read reported %d days", days)
	}
	mock.ExpectQuery("GetDVRRetentionDays").WithArgs("recording").
		WillReturnRows(sqlmock.NewRows([]string{"dvr_retention_days"}).AddRow(nil))
	if days, err := readPersistedRetentionDays(t.Context(), "recording"); err != nil || days != 0 {
		t.Fatalf("keep forever = %d, %v, want 0", days, err)
	}
}
