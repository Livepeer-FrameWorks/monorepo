package handlers

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
)

func TestDisableAutomaticTopupClosesUnsubmittedAttemptsInOneTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tenant := "5b0a8d4e-1f6c-4a3e-9d7b-2c8e1f0a9b3d"
	mock.ExpectBegin()
	mock.ExpectExec("DisableAutomaticTopup").WithArgs("owner", tenant).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("CloseUnsubmittedAutomaticTopups").WithArgs(tenant).WillReturnRows(
		sqlmock.NewRows([]string{"id", "topup_id", "status"}).
			AddRow("a-reserved", "t-reserved", "cancelled"))
	mock.ExpectExec("CancelAutomaticTopupPendingFunding").WithArgs(tenant, "t-reserved").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	svc := &Service{db: db, logger: logrus.New()}
	if err := svc.DisableAutomaticTopup(context.Background(), tenant, "owner"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("disable did not close the tenant's unsubmitted attempts with the settings change: %v", err)
	}
}
