package handlers

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type primaryUserCommodore struct {
	mockCommodoreClient
	user *commodorepb.GetTenantPrimaryUserResponse
	err  error
}

func (c *primaryUserCommodore) GetTenantPrimaryUser(context.Context, string) (*commodorepb.GetTenantPrimaryUserResponse, error) {
	return c.user, c.err
}

func TestPrepaidPaymentNoticeWithoutAnAddressWaitsForOne(t *testing.T) {
	const (
		tenant      = "11111111-1111-4111-8111-111111111111"
		noRecipient = "no billing email and no verified admin email"
	)
	for name, tc := range map[string]struct {
		commodore  *primaryUserCommodore
		storedErr  string
		wantStored string
		wantLogs   string
	}{
		"account without any user": {
			commodore:  &primaryUserCommodore{err: status.Error(codes.NotFound, "no users found for tenant")},
			wantStored: noRecipient, wantLogs: "Payment notice waits for a billing email",
		},
		"unverified address": {
			commodore:  &primaryUserCommodore{user: &commodorepb.GetTenantPrimaryUserResponse{Email: "a@example.test"}},
			wantStored: noRecipient, wantLogs: "Payment notice waits for a billing email",
		},
		"still without an address": {
			commodore: &primaryUserCommodore{err: status.Error(codes.NotFound, "no users found for tenant")},
			storedErr: noRecipient, wantStored: noRecipient,
		},
		"address lookup failed": {
			commodore:  &primaryUserCommodore{err: status.Error(codes.Unavailable, "down")},
			wantStored: "look up the tenant's admin email", wantLogs: "Payment notice awaits retry",
		},
		"verified address appeared": {
			commodore: &primaryUserCommodore{user: &commodorepb.GetTenantPrimaryUserResponse{Email: "a@example.test", FreeTierEligible: true}},
			storedErr: noRecipient, wantStored: "web app URL not configured", wantLogs: "Payment notice awaits retry",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("-- name: ListPrepaidPaymentNotices").WillReturnRows(sqlmock.NewRows([]string{
				"tenant_id", "recipient", "tenant_name", "kind", "balance_cents", "grace_ends_at", "grace_credit_cents", "free_recovery_until", "last_error",
			}).AddRow(tenant, "", "", "low", 100, nil, 0, nil, tc.storedErr))
			mock.ExpectExec("-- name: ClaimPrepaidPaymentNotice").WillReturnResult(sqlmock.NewResult(0, 1))
			var stored driver.Value
			mock.ExpectExec("-- name: FinishPrepaidPaymentNotice").
				WithArgs("low", false, captureArg{&stored}, tenant, nil, nil).WillReturnResult(sqlmock.NewResult(0, 1))

			logger := logging.NewLogger()
			hook := logrustest.NewLocal(logger)
			jm := &JobManager{db: db, logger: logger, billing: &Service{emailService: unreachableMailServer()}, commodoreClient: tc.commodore}
			jm.prepaidPaymentNoticeTick(t.Context())

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if text, ok := stored.(string); !ok || !strings.HasPrefix(text, tc.wantStored) {
				t.Errorf("stored reason %v, want %q", stored, tc.wantStored)
			}
			var logs []string
			for _, entry := range hook.AllEntries() {
				logs = append(logs, entry.Message)
			}
			if got := strings.Join(logs, "; "); got != tc.wantLogs {
				t.Errorf("logged %q, want %q", got, tc.wantLogs)
			}
		})
	}
}

// unreachableMailServer is a configured mail service whose every send fails.
func unreachableMailServer() *EmailService {
	return &EmailService{smtpHost: "127.0.0.1", smtpPort: 1, fromEmail: "billing@example.test", allowInsecure: true, logger: logging.NewLogger()}
}

func TestSuspensionNoticeFallsBackToTheVerifiedAdminEmail(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("-- name: GetTenantBillingEmail").WillReturnRows(sqlmock.NewRows([]string{"billing_email"}).AddRow(nil))
	logger := logging.NewLogger()
	hook := logrustest.NewLocal(logger)
	commodore := &primaryUserCommodore{user: &commodorepb.GetTenantPrimaryUserResponse{Email: "a@example.test", FreeTierEligible: true}}
	enforcer := NewThresholdEnforcer(db, logger, commodore, unreachableMailServer(), &Service{db: db, logger: logger}, nil)
	enforcer.notifyTenantSuspended("tenant", -1000)
	if last := hook.LastEntry(); last == nil || last.Message != "Failed to send suspension notification email" {
		t.Fatalf("no email was attempted: %+v", last)
	}
}

type captureArg struct{ into *driver.Value }

func (c captureArg) Match(v driver.Value) bool { *c.into = v; return true }

func TestBillingRecipientPrefersTheBillingEmail(t *testing.T) {
	commodore := &primaryUserCommodore{err: errors.New("must not be asked")}
	if got, err := billingRecipient(t.Context(), commodore, "tenant", " billing@example.test "); err != nil || got != "billing@example.test" {
		t.Fatalf("recipient = %q, %v", got, err)
	}
}
