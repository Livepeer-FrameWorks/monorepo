package control

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/yugabyte/pgx/v5/pgconn"
)

const refusedRestartCommit = "Commit of transaction that requires restart is not allowed"

func TestInventoryTxReplaysCommitThatRequiresRestart(t *testing.T) {
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE inventory").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit().WillReturnError(&pgconn.PgError{Severity: "ERROR", Code: "XX000", Message: refusedRestartCommit})
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE inventory").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	replaysBefore := commitReplaysOf("node-replay")
	attempts := 0
	err = withInventoryTx(context.Background(), "node-replay", conn, func(tx *sql.Tx) error {
		attempts++
		_, execErr := tx.ExecContext(context.Background(), "UPDATE inventory SET x = 1")
		return execErr
	})
	if err != nil {
		t.Fatalf("withInventoryTx = %v after %d attempts, want the refused commit replayed", err, attempts)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if got := commitReplaysOf("node-replay") - replaysBefore; got != 1 {
		t.Fatalf("inventory diagnostics counted %d commit replays for the node, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func commitReplaysOf(nodeID string) int64 {
	for _, d := range state.DefaultManager().InventoryDiagnostics() {
		if d.NodeID == nodeID {
			return d.CommitRestartReplays
		}
	}
	return 0
}

func TestInventoryTxDoesNotReplayOtherInternalErrors(t *testing.T) {
	for name, failure := range map[string]struct {
		commit bool
		err    error
	}{
		"other XX000 at commit":       {commit: true, err: &pgconn.PgError{Severity: "ERROR", Code: "XX000", Message: "Timed out waiting for tablet"}},
		"restart text in a statement": {commit: false, err: &pgconn.PgError{Severity: "ERROR", Code: "XX000", Message: refusedRestartCommit}},
		"plain error at commit":       {commit: true, err: sql.ErrConnDone},
	} {
		t.Run(name, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			mock.ExpectBegin()
			if failure.commit {
				mock.ExpectExec("UPDATE inventory").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit().WillReturnError(failure.err)
			} else {
				mock.ExpectExec("UPDATE inventory").WillReturnError(failure.err)
				mock.ExpectRollback()
			}

			attempts := 0
			err = withInventoryTx(context.Background(), "node-1", conn, func(tx *sql.Tx) error {
				attempts++
				_, execErr := tx.ExecContext(context.Background(), "UPDATE inventory SET x = 1")
				return execErr
			})
			if err == nil {
				t.Fatal("withInventoryTx succeeded, want the error returned")
			}
			if attempts != 1 {
				t.Fatalf("attempts = %d, want 1", attempts)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
