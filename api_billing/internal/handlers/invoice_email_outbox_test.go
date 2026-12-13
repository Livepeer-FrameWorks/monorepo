package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/outbox"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	invoiceEmailOutboxID  = "93000000-0000-4000-8000-000000000001"
	invoiceEmailInvoiceID = "94000000-0000-4000-8000-000000000001"
	invoiceEmailTenantID  = "95000000-0000-4000-8000-000000000001"
)

// Another replica may re-claim a row once its lease ends. The store renews
// the leases of a batch while its emails are sent, so a live replica keeps a
// batch that takes many leases, and a replica that vanished mid-batch releases
// its unsent rows within about a minute.
func TestInvoiceEmailOutboxLeaseIsRenewedAndReleasesASilentWorkerWithinAMinute(t *testing.T) {
	cfg := invoiceEmailOutboxConfig()
	if cfg.Lease > time.Minute {
		t.Fatalf("invoice email outbox lease = %s, want at most a minute", cfg.Lease)
	}
	if _, ok := any(&invoiceEmailOutboxStore{}).(outbox.LeaseRenewer); !ok {
		t.Fatal("the invoice email outbox store does not renew leases; a lease shorter than a batch would send emails twice")
	}
}

// The renewal is fenced on the claim's tenant and lease token and on the row
// being unsent, and reports a row it did not touch as lost.
func TestInvoiceEmailOutboxRenewLeaseIsTokenFenced(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	store := &invoiceEmailOutboxStore{db: db}
	claimID := invoiceEmailClaimID(invoiceEmailTenantID, invoiceEmailOutboxID)
	const token = "96000000-0000-4000-8000-000000000001"

	renew := `UPDATE purser\.invoice_email_outbox\s+SET claimed_at = NOW\(\).*lease_token = .*sent_at IS NULL`
	mock.ExpectExec(renew).WithArgs(time.Minute.Milliseconds(), invoiceEmailOutboxID, invoiceEmailTenantID, token).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(renew).WithArgs(time.Minute.Milliseconds(), invoiceEmailOutboxID, invoiceEmailTenantID, token).WillReturnResult(sqlmock.NewResult(0, 0))
	if held, err := store.RenewLease(context.Background(), claimID, token, time.Minute); err != nil || !held {
		t.Fatalf("renew held=%v err=%v, want held", held, err)
	}
	if held, err := store.RenewLease(context.Background(), claimID, token, time.Minute); err != nil || held {
		t.Fatalf("renew of an untouched row held=%v err=%v, want not held", held, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueueInvoiceEmailOnlyForPermanentInvoice(t *testing.T) {
	db, mock, setupErr := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if setupErr != nil {
		t.Fatalf("sqlmock: %v", setupErr)
	}
	defer db.Close()

	for _, status := range []string{"draft", "manual_review"} {
		mock.ExpectBegin()
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("begin %s: %v", status, err)
		}
		if err := enqueueInvoiceEmailTx(context.Background(), tx, "invoice-1", "tenant-1", "billing@example.com", status); err != nil {
			t.Fatalf("enqueue %s: %v", status, err)
		}
		mock.ExpectCommit()
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit %s: %v", status, err)
		}
	}

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO purser\.invoice_email_outbox`).
		WithArgs("invoice-1", "tenant-1", "billing@example.com").
		WillReturnResult(sqlmock.NewResult(0, 1))
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin pending: %v", err)
	}
	if err := enqueueInvoiceEmailTx(context.Background(), tx, "invoice-1", "tenant-1", " billing@example.com ", "pending"); err != nil {
		t.Fatalf("enqueue pending: %v", err)
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit pending: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestInvoiceEmailDispatcherReadsPermanentHeaderAndLineItems(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	dueDate := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM purser\.billing_invoices\s+WHERE id = \$1::text::uuid\s+AND tenant_id = \$2::text::uuid`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"net_eur_cents", "vat_eur_cents", "gross_eur_cents", "tax_status", "tax_summary",
			"amount", "metered_amount", "gross_metered_amount", "currency", "due_date", "status",
			"presentment_amount_cents", "presentment_currency", "presentment_units_per_eur", "presentment_reference_date",
		}).AddRow(nil, nil, nil, "legacy_unknown", []byte(`[]`), 19.75, 9.75, 9.75, "EUR", dueDate, "pending", 2313, "USD", "1.1712000000", "2026-09-01"))
	mock.ExpectQuery(`FROM purser\.invoice_line_items\s+WHERE invoice_id = \$1::text::uuid\s+AND tenant_id = \$2::text::uuid`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"description", "unit", "dimensions", "cluster_id", "cluster_kind",
			"quantity", "unit_price", "amount", "currency", "pricing_source",
		}).AddRow("H.264 transcode", "second", []byte(`{"output_codec":"h264"}`), "cluster-a", "platform_official", "3600", "0.0025", "9.00", "EUR", "cluster_metered"))

	var delivered []EmailInvoiceLineItem
	dispatcher := &invoiceEmailDispatcher{
		jobs: &JobManager{db: db},
		send: func(recipient, invoiceID string, amount, meteredAmount, grossMeteredAmount float64, currency string, gotDueDate time.Time, lineItems []EmailInvoiceLineItem, fx EmailFX) error {
			if recipient != "billing@example.com" || invoiceID != "invoice-1" || amount != 23.13 || currency != "USD" || !gotDueDate.Equal(dueDate) {
				t.Errorf("unexpected email header: recipient=%s invoice=%s amount=%v currency=%s due=%s", recipient, invoiceID, amount, currency, gotDueDate)
			}
			if fx != (EmailFX{EURAmount: "19.75", UnitsPerEUR: "1.1712", ReferenceDate: "2026-09-01"}) {
				t.Errorf("invoice EUR total, rate and date = %+v", fx)
			}
			delivered = lineItems
			return nil
		},
	}
	failed, err := dispatcher.Dispatch(context.Background(), invoiceEmailPayload{
		InvoiceID: "invoice-1", TenantID: "tenant-1", Recipient: "billing@example.com",
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("Dispatch = (%v, %v)", failed, err)
	}
	if len(delivered) != 1 || delivered[0].Unit != "second" || delivered[0].DimensionLabel != "output codec: h264" {
		t.Fatalf("delivered line items = %+v", delivered)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestInvoiceEmailOutboxClaimLeasesRowsForHorizontalWorkers(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery(`FROM purser\.invoice_email_outbox[\s\S]+FOR UPDATE SKIP LOCKED`).
		WithArgs(invoiceEmailPreRenewalLease.Milliseconds(), 10).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "invoice_id", "tenant_id", "recipient", "notification_type", "reminder_stage", "attempts",
		}).AddRow(invoiceEmailOutboxID, invoiceEmailInvoiceID, invoiceEmailTenantID, "billing@example.com", "overdue_reminder", 7, 2))
	mock.ExpectExec(`UPDATE purser\.invoice_email_outbox[\s\S]+leased_until = NOW\(\) \+ \(\$1[\s\S]+WHERE id = \$3 AND tenant_id = \$4`).
		WithArgs((2 * time.Minute).Milliseconds(), sqlmock.AnyArg(), invoiceEmailOutboxID, invoiceEmailTenantID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	claims, err := (&invoiceEmailOutboxStore{db: db}).ClaimBatch(context.Background(), 10, 2*time.Minute)
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	if len(claims) != 1 || claims[0].ID != invoiceEmailTenantID+"/"+invoiceEmailOutboxID || claims[0].LeaseToken == "" || claims[0].Attempts != 2 {
		t.Fatalf("claims = %+v", claims)
	}
	if claims[0].Payload.InvoiceID != invoiceEmailInvoiceID || claims[0].Payload.Recipient != "billing@example.com" ||
		claims[0].Payload.NotificationType != overdueReminderNotification || claims[0].Payload.ReminderStage != 7 {
		t.Fatalf("claim payload = %+v", claims[0].Payload)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

var overdueReminderColumns = []string{
	"amount_due_cents", "currency", "eur_amount_cents", "presentment_units_per_eur", "presentment_reference_date",
	"due_date", "status", "latest_reminder_stage",
}

func TestInvoiceEmailDispatcherSendsOutstandingOverdueAmount(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	dueDate := time.Now().Add(-8 * 24 * time.Hour)
	mock.ExpectQuery(`SELECT GREATEST[\s\S]+FROM purser\.billing_invoices bi[\s\S]+WHERE bi\.id = \$1::text::uuid[\s\S]+AND bi\.tenant_id = \$2::text::uuid`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows(overdueReminderColumns).
			AddRow(425, "GBP", 1990, "0.8636", "2026-09-01", dueDate, "overdue", 7))

	called := false
	dispatcher := &invoiceEmailDispatcher{
		jobs: &JobManager{db: db},
		sendReminder: func(recipient, invoiceID string, amount float64, currency string, daysPastDue int, fx EmailFX) error {
			called = true
			if recipient != "billing@example.com" || invoiceID != "invoice-1" || amount != 4.25 || currency != "GBP" || daysPastDue < 7 {
				t.Fatalf("unexpected reminder: recipient=%s invoice=%s amount=%v currency=%s days=%d", recipient, invoiceID, amount, currency, daysPastDue)
			}
			if fx != (EmailFX{EURAmount: "19.90", UnitsPerEUR: "0.8636", ReferenceDate: "2026-09-01"}) {
				t.Fatalf("reminder EUR total, rate and date = %+v", fx)
			}
			return nil
		},
	}
	failed, err := dispatcher.Dispatch(context.Background(), invoiceEmailPayload{
		InvoiceID:        "invoice-1",
		TenantID:         "tenant-1",
		Recipient:        "billing@example.com",
		NotificationType: overdueReminderNotification,
		ReminderStage:    7,
	})
	if err != nil || len(failed) != 0 || !called {
		t.Fatalf("Dispatch = (%v, %v), called=%v", failed, err, called)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestInvoiceEmailDispatcherSkipsSettledReminder(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT GREATEST[\s\S]+FROM purser\.billing_invoices bi`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows(overdueReminderColumns).
			AddRow(0, "EUR", 1990, "1.0000000000", "2026-09-01", time.Now().Add(-8*24*time.Hour), "paid", 7))
	dispatcher := &invoiceEmailDispatcher{
		jobs: &JobManager{db: db},
		sendReminder: func(string, string, float64, string, int, EmailFX) error {
			t.Fatal("settled reminder must not be sent")
			return nil
		},
	}
	failed, err := dispatcher.Dispatch(context.Background(), invoiceEmailPayload{
		InvoiceID: "invoice-1", TenantID: "tenant-1", NotificationType: overdueReminderNotification, ReminderStage: 7,
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("Dispatch = (%v, %v)", failed, err)
	}
}

func TestInvoiceEmailDispatcherSkipsSupersededReminderStage(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT GREATEST[\s\S]+FROM purser\.billing_invoices bi`).
		WithArgs("invoice-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows(overdueReminderColumns).
			AddRow(425, "EUR", 425, "1.0000000000", "2026-09-01", time.Now().Add(-8*24*time.Hour), "overdue", 7))
	dispatcher := &invoiceEmailDispatcher{
		jobs: &JobManager{db: db},
		sendReminder: func(string, string, float64, string, int, EmailFX) error {
			t.Fatal("superseded stage must not be sent")
			return nil
		},
	}
	failed, err := dispatcher.Dispatch(context.Background(), invoiceEmailPayload{
		InvoiceID: "invoice-1", TenantID: "tenant-1", NotificationType: overdueReminderNotification, ReminderStage: 1,
	})
	if err != nil || len(failed) != 0 {
		t.Fatalf("Dispatch = (%v, %v)", failed, err)
	}
}
