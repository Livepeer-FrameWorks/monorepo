package handlers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/appconfig/appconfigtest"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
)

type reminderOwner struct {
	mockCommodoreClient
	email string
}

func (o *reminderOwner) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return &commodorepb.GetTenantPrimaryUserResponse{Email: o.email, Name: "Ada"}, nil
}

// A due tenant's reminder is claimed before it is sent, and a tenant whose
// claim another sweep already took gets none.
func TestVerificationRemindersClaimBeforeSending(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const first, second = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	signedUp := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`ListVerificationReminderPage`).WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "created_at", "due"}).
		AddRow(first, signedUp, true).AddRow(second, signedUp, true))
	mock.ExpectExec(`ClaimVerificationReminder`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`ClaimVerificationReminder`).WillReturnResult(sqlmock.NewResult(0, 0))
	jm := &JobManager{db: db, logger: logging.NewLogger(), commodoreClient: &reminderOwner{email: "ada@example.com"}}
	var sent []string
	jm.sendDueVerificationReminders(context.Background(), func(email, name string) error {
		sent = append(sent, email)
		return nil
	})
	if len(sent) != 1 || sent[0] != "ada@example.com" {
		t.Fatalf("sent = %v, want one reminder", sent)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A page of tenants none of which are due does not end the sweep: it moves
// past the page's last sign-up and reminds a due tenant on the next page.
func TestVerificationRemindersPageThroughTheSignUpWindow(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	signedUp := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	full := sqlmock.NewRows([]string{"tenant_id", "created_at", "due"})
	var last string
	for i := 1; i <= verificationReminderPageSize; i++ {
		last = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		full.AddRow(last, signedUp, false)
	}
	const due = "00000000-0000-4000-8000-000000009999"
	mock.ExpectQuery(`ListVerificationReminderPage`).WithArgs(time.Unix(0, 0).UTC(), uuid.Nil).WillReturnRows(full)
	mock.ExpectQuery(`ListVerificationReminderPage`).WithArgs(signedUp, uuid.MustParse(last)).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "created_at", "due"}).AddRow(due, signedUp, true))
	mock.ExpectExec(`ClaimVerificationReminder`).WillReturnResult(sqlmock.NewResult(0, 1))
	jm := &JobManager{db: db, logger: logging.NewLogger(), commodoreClient: &reminderOwner{email: "ada@example.com"}}
	var sent []string
	jm.sendDueVerificationReminders(context.Background(), func(email, name string) error {
		sent = append(sent, email)
		return nil
	})
	if len(sent) != 1 {
		t.Fatalf("sent = %v, want the due tenant on the second page reminded", sent)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The reminder explains preview against public playback and links the
// verification page.
func TestVerificationReminderTemplate(t *testing.T) {
	appconfigtest.Set(t, "WEBAPP_PUBLIC_URL", "https://app.example.test")
	body, err := (&EmailService{}).renderBillingTemplate("verification_reminder", EmailData{TenantName: "Ada", LoginURL: "https://app.example.test/account/verify"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Verify your account to go public", "only you can watch them until you verify", "Add a card (no charge)", "video imports from a URL", "https://app.example.test/account/verify", "Verify now"} {
		if !strings.Contains(body, want) {
			t.Errorf("reminder lacks %q", want)
		}
	}
}
