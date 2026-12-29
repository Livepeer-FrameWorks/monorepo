package erasure

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/lib/pq"
)

// Live traffic can make a batch lose a conflict. The batch then runs again in a
// new transaction, with the settings that the erasure's triggers read.
func TestBatchThatLosesAConflictRunsAgain(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	b := &sqlBuilder{db: &Database{}, tenant: "tenant-a"}

	mock.ExpectBegin()
	mock.ExpectExec("set_config").WithArgs(erasingSetting, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM media").WillReturnError(&pq.Error{Code: "40001", Message: "conflicts with higher priority transaction"})
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectExec("set_config").WithArgs(erasingSetting, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM media").WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()

	affected, err := b.run(context.Background(), conn, "DELETE FROM media WHERE id = ANY($1)", []any{"{1,2,3}"})
	if err != nil || affected != 3 {
		t.Fatalf("affected %d, error %v; want the batch replayed and its 3 rows counted once", affected, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
