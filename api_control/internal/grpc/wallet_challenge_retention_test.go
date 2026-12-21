package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestWalletChallengeRetentionDeletesExpiredAndConsumedKeys(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	const expiredID = "50000000-0000-4000-8000-000000000091"
	const consumedID = "50000000-0000-4000-8000-000000000092"
	mock.ExpectQuery(`FROM commodore.wallet_auth_challenges\s+WHERE consumed_at IS NULL\s+AND expires_at <`).
		WithArgs(int32(100)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(expiredID))
	mock.ExpectExec(`DELETE FROM commodore.wallet_auth_challenges`).WithArgs(expiredID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM commodore.wallet_auth_challenges\s+WHERE consumed_at <`).
		WithArgs(int32(100)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(consumedID))
	mock.ExpectExec(`DELETE FROM commodore.wallet_auth_challenges`).WithArgs(consumedID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DeleteFullWalletSignupBudgets").WithArgs(int32(100)).WillReturnResult(sqlmock.NewResult(0, 3))
	deleted, err := s.sweepWalletChallengeRetention(context.Background())
	if err != nil || deleted != 5 {
		t.Fatalf("wallet challenge cleanup deleted=%d err=%v, want both keys and three full budgets", deleted, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
