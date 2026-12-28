package grpc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
)

func expectTenantSuspended(mock sqlmock.Sqlmock, tenantID string, suspended bool) {
	mock.ExpectQuery("IsTenantSuspended").WithArgs(tenantID).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(suspended))
}

// A refused wallet keeps one typed reason on the wire, and the exact reason in
// the operator's log and metric.
func TestRefusedWalletSignInRecordsItsReason(t *testing.T) {
	const signer = "4c0883a69102937d6231471b5dbb6204fe51296170827922b7a56c91b8b56d09"
	inactive := func(suspended bool) func(sqlmock.Sqlmock, string) {
		return func(mock sqlmock.Sqlmock, address string) {
			expectWalletNotBlocked(mock)
			mock.ExpectQuery(`FROM commodore.wallet_identities`).WithArgs("ethereum", address).
				WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "user_id"}).AddRow(testTenantID, sessionTestUserID))
			mock.ExpectExec(`UPDATE commodore.wallet_identities`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(`FROM commodore.users`).WithArgs(sessionTestUserID, testTenantID).
				WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "email", "first_name", "last_name", "role", "permissions", "is_active", "verified", "last_login_at", "created_at", "updated_at", "platform_operator"}).
					AddRow(sessionTestUserID, testTenantID, "wallet@example.com", nil, nil, "owner", "{}", false, true, nil, time.Now(), time.Now(), false))
			expectTenantSuspended(mock, testTenantID, suspended)
		}
	}
	for _, tc := range []struct {
		reason string
		setup  func(sqlmock.Sqlmock, string)
		is     func(error) bool
	}{
		{"wallet_blocked", func(mock sqlmock.Sqlmock, address string) {
			mock.ExpectQuery("FindActiveBlocklistEntry").WithArgs("wallet_address", address).
				WillReturnRows(sqlmock.NewRows(blocklistEntryColumns).AddRow(blockedEntryID, "wallet_address", address, "abuse", "op", time.Now(), nil, nil, "abuse"))
		}, grpcutil.IsSignupRefused},
		{"account_suspended", inactive(true), grpcutil.IsSuspendedSignIn},
		{"account_inactive", inactive(false), grpcutil.IsAccountDeactivated},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			logger, hook := logrustest.NewNullLogger()
			s.logger = logger
			refusals := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "wallet_sign_in_refusals_total"}, []string{"reason"})
			s.metrics = &ServerMetrics{WalletSignInRefusals: refusals}
			message := "Sign in to FrameWorks. Nonce: " + tc.reason
			address, signature, err := auth.SignWalletMessage(signer, message)
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectQuery(`UPDATE commodore.wallet_auth_challenges`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("challenge"))
			tc.setup(mock, address)
			ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
			_, err = s.VerifyWalletAuth(ctx, &commodorepb.WalletLoginRequest{WalletAddress: address, Message: message, Signature: signature})
			if !tc.is(err) || strings.Contains(fmt.Sprint(err), tc.reason) {
				t.Fatalf("refusal = %v", err)
			}
			if got := testutil.ToFloat64(refusals.WithLabelValues(tc.reason)); got != 1 {
				t.Errorf("metric %s = %v, want 1", tc.reason, got)
			}
			logged := false
			for _, entry := range hook.AllEntries() {
				logged = logged || entry.Data["refusal_reason"] == tc.reason && entry.Data["wallet_address"] == address
			}
			if !logged {
				t.Errorf("no log entry names %s", tc.reason)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A top-up lifts a billing suspension, not an arrangement that ended.
func TestEndedArrangementIsNotToldToTopUp(t *testing.T) {
	for _, ended := range []bool{true, false} {
		fake := &purserEntitlementFake{
			admission: func(context.Context, *purserpb.GetTenantAdmissionStatusRequest) (*purserpb.GetTenantAdmissionStatusResponse, error) {
				return &purserpb.GetTenantAdmissionStatusResponse{IsSuspended: true, GrantExpired: ended}, nil
			},
		}
		s := &CommodoreServer{logger: logrus.New(), purserClient: startPurserEntitlementFake(t, fake)}
		_, err := s.CreateClip(manualDVRContext(), &sharedpb.CreateClipRequest{})
		wantStatus, wantText := codes.PermissionDenied, "account suspended - please top up your balance to create clips"
		if ended {
			wantStatus, wantText = codes.FailedPrecondition, "billing arrangement has expired - choose a plan to create clips"
		}
		if status.Code(err) != wantStatus || status.Convert(err).Message() != wantText {
			t.Errorf("ended=%v: %v, want %s %q", ended, err, wantStatus, wantText)
		}
	}
}

// The stream key of a suspended account is refused as suspended; inactive is
// the owner's own user being deactivated.
func TestStreamKeyRefusalTellsSuspendedFromDeactivated(t *testing.T) {
	for suspended, want := range map[bool]commodorepb.StreamKeyRejectionReason{
		true:  commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_TENANT_SUSPENDED,
		false: commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_USER_INACTIVE,
	} {
		s, mock, done := newMockServer(t)
		mock.ExpectQuery("FROM commodore.streams").WithArgs("key").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
			AddRow("stream-id", "user-id", testTenantID, "internal", false, true, "pk_test123", "push", nil, nil, "", false))
		expectTenantSuspended(mock, testTenantID, suspended)
		response, err := s.ValidateStreamKey(serviceCtx(), &commodorepb.ValidateStreamKeyRequest{StreamKey: "key"})
		if err != nil || response.GetValid() || response.GetRejectionReason() != want {
			t.Errorf("suspended=%v: %+v, %v; want %s", suspended, response, err, want)
		}
		done()
	}
}
