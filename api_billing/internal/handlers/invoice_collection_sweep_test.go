package handlers

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sirupsen/logrus"
)

func TestRetryJobReleasesLostAttemptsAndSweepsInvoicesAwaitingCollection(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectExec("ReleaseStuckProviderPaymentAttempts").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("ListProviderPaymentAttemptsForRetry").WillReturnRows(sqlmock.NewRows([]string{"provider", "tenant_id", "invoice_id", "amount", "currency"}))
	mock.ExpectQuery("ListInvoicesAwaitingCollection").WillReturnRows(sqlmock.NewRows([]string{"invoice_id", "tenant_id", "provider", "amount_minor", "currency"}))

	jm := &JobManager{db: db, logger: logrus.New()}
	jm.retryProviderPaymentAttempts(context.Background())
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("the retry job did not release lost attempts and sweep marked invoices: %v", err)
	}
}
