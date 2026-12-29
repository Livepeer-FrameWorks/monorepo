package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
)

func expectTenantLimitLock(mock sqlmock.Sqlmock) {
	mock.ExpectExec("LockTenantResourceLimits").WithArgs(testTenantID).WillReturnResult(sqlmock.NewResult(0, 1))
}

func expectTenantStreams(mock sqlmock.Sqlmock, count int) {
	expectTenantLimitLock(mock)
	mock.ExpectQuery("CountTenantStreams").WithArgs(testTenantID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
}

func expectTenantPushTargets(mock sqlmock.Sqlmock, count int) {
	mock.ExpectQuery("CountTenantPushTargets").WithArgs(testTenantID).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
}

func wantResourceLimit(t *testing.T, err error, resource grpcutil.LimitedResource, limit int) {
	t.Helper()
	_, got, gotLimit, ok := grpcutil.ResourceLimitState(err)
	if !ok || got != resource || gotLimit != limit {
		t.Fatalf("error = %v, want the %s limit of %d", err, resource, limit)
	}
}

func TestCreateStreamRefusedAtTheAccountLimit(t *testing.T) {
	for _, stored := range []int{resourcelimits.StreamsPerTenant, resourcelimits.StreamsPerTenant + 5} {
		s, mock, done := newMockServer(t)
		mock.ExpectBegin()
		expectTenantStreams(mock, stored)
		mock.ExpectRollback()
		_, err := s.CreateStream(ctxAs("u1", testTenantID, "owner"), &commodorepb.CreateStreamRequest{Title: "one more"})
		wantResourceLimit(t, err, grpcutil.LimitedStreams, resourcelimits.StreamsPerTenant)
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		done()
	}
}

func TestCreatePushTargetRefusedAtALimit(t *testing.T) {
	for _, tc := range []struct {
		name             string
		onStream, tenant int
		resource         grpcutil.LimitedResource
		limit            int
	}{
		{"stream", resourcelimits.RestreamTargetsPerStream, 0, grpcutil.LimitedStreamRestreamTargets, resourcelimits.RestreamTargetsPerStream},
		{"stream_above", resourcelimits.RestreamTargetsPerStream + 3, 0, grpcutil.LimitedStreamRestreamTargets, resourcelimits.RestreamTargetsPerStream},
		{"tenant", 2, resourcelimits.RestreamTargetsPerTenant, grpcutil.LimitedTenantRestreamTargets, resourcelimits.RestreamTargetsPerTenant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, enc, done := newPushTargetTestServer(t)
			defer done()
			rows := pushTargetRows()
			now := time.Now()
			for i := range tc.onStream {
				stored, err := enc.Encrypt(fmt.Sprintf("rtmp://live.example.com/app/key-%d", i))
				if err != nil {
					t.Fatal(err)
				}
				rows.AddRow(fmt.Sprintf("pt-%d", i), someStreamID, "custom", "n", stored, "AUTO", false, "idle", "unspecified", nil, nil, now, now)
			}
			expectNoBlockedValues(mock, "target_host")
			mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
			mock.ExpectBegin()
			expectTenantLimitLock(mock)
			mock.ExpectQuery("ListPushTargets").WithArgs(someStreamID, testTenantID, "u1", true).WillReturnRows(rows)
			if tc.tenant > 0 {
				expectTenantPushTargets(mock, tc.tenant)
			}
			mock.ExpectRollback()
			_, err := s.CreatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.CreatePushTargetRequest{
				StreamId: someStreamID, Name: "one more", TargetUri: "rtmp://live.example.com/app/new-key",
			})
			wantResourceLimit(t, err, tc.resource, tc.limit)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnablingAPushTargetRespectsTheStreamLimit(t *testing.T) {
	enable := true
	call := func(t *testing.T, enabled bool, siblings int) (error, error) {
		t.Helper()
		s, mock, enc, done := newPushTargetTestServer(t)
		defer done()
		mock.ExpectBegin()
		expectTenantLimitLock(mock)
		mock.ExpectQuery("GetPushTargetEnablement").WithArgs(somePushTargetID, testTenantID, "u1", true).
			WillReturnRows(sqlmock.NewRows([]string{"is_enabled", "enabled_siblings"}).AddRow(enabled, siblings))
		if enabled || siblings < resourcelimits.RestreamTargetsPerStream {
			stored, err := enc.Encrypt("rtmp://live.example.com/app/key")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			mock.ExpectQuery("UPDATE commodore.push_targets").WillReturnRows(pushTargetRows().
				AddRow(somePushTargetID, someStreamID, "custom", "n", stored, "AUTO", true, "idle", "unspecified", nil, nil, now, now))
			expectDualEventInsert(mock, "stream.updated", eventStreamUpdated)
			mock.ExpectCommit()
		} else {
			mock.ExpectRollback()
		}
		_, err := s.UpdatePushTarget(ctxAs("u1", testTenantID, "owner"), &commodorepb.UpdatePushTargetRequest{Id: somePushTargetID, IsEnabled: &enable})
		return err, mock.ExpectationsWereMet()
	}
	t.Run("refused_when_the_stream_is_full", func(t *testing.T) {
		err, unmet := call(t, false, resourcelimits.RestreamTargetsPerStream)
		wantResourceLimit(t, err, grpcutil.LimitedEnabledTargets, resourcelimits.RestreamTargetsPerStream)
		if unmet != nil {
			t.Fatal(unmet)
		}
	})
	t.Run("last_slot", func(t *testing.T) {
		if err, unmet := call(t, false, resourcelimits.RestreamTargetsPerStream-1); err != nil || unmet != nil {
			t.Fatalf("enable into the last slot: %v, %v", err, unmet)
		}
	})
	t.Run("already_enabled_above_the_limit", func(t *testing.T) {
		if err, unmet := call(t, true, resourcelimits.RestreamTargetsPerStream+10); err != nil || unmet != nil {
			t.Fatalf("re-saving an enabled target: %v, %v", err, unmet)
		}
	})
}

func expectWalletSignupTaken(mock sqlmock.Sqlmock, network string, taken int64) {
	mock.ExpectExec("TakeWalletSignup").
		WithArgs(network, int64(walletSignupRefill/time.Second), int64(walletSignupBurst)).
		WillReturnResult(sqlmock.NewResult(0, taken))
}

func newWalletRequest() *commodorepb.GetOrCreateWalletUserRequest {
	return &commodorepb.GetOrCreateWalletUserRequest{ChainType: string(auth.ChainEthereum), WalletAddress: ethAddr}
}

func TestNewWalletRefusedWhenItsNetworkSpentItsBudget(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
	expectSignupsPaused(mock, "wallet", false)
	expectNoBlockedValues(mock, "signup_cidr")
	expectSignupNetwork(mock, "2001:db8:1:2:3::5", "")
	expectWalletSignupTaken(mock, "2001:db8:1:2::/64", 0)
	fullIn := int64(walletSignupBurst)*int64(walletSignupRefill/time.Second) - 60
	mock.ExpectQuery("GetWalletSignupFullIn").WithArgs("2001:db8:1:2::/64").
		WillReturnRows(sqlmock.NewRows([]string{"full_in_seconds"}).AddRow(fullIn))
	_, err := s.GetOrCreateWalletUser(clientAt("2001:db8:1:2:3::5"), newWalletRequest())
	want := walletSignupRefill - time.Minute
	if retryAfter, ok := grpcutil.SignupRateLimited(err); !ok || retryAfter != want {
		t.Fatalf("error = %v (retry %v), want a sign-up rate limit with retry %v", err, retryAfter, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Accounts created without a client address share one budget, and one whose
// creation fails afterwards is given back.
func TestFailedWalletSignupReturnsItsBudget(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
	expectSignupsPaused(mock, "wallet", false)
	expectWalletSignupTaken(mock, "unknown", 1)
	mock.ExpectExec("ReturnWalletSignup").WithArgs(int64(walletSignupRefill/time.Second), "unknown").WillReturnResult(sqlmock.NewResult(0, 1))
	_, err := s.GetOrCreateWalletUser(context.Background(), newWalletRequest())
	wantCode(t, err, codes.Internal)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNewWalletFailsClosedWhenItsBudgetIsUnreadable(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	expectWalletNotBlocked(mock)
	mock.ExpectQuery("FROM commodore.wallet_identities").WillReturnError(sql.ErrNoRows)
	expectSignupsPaused(mock, "wallet", false)
	mock.ExpectExec("TakeWalletSignup").WillReturnError(context.DeadlineExceeded)
	_, err := s.GetOrCreateWalletUser(context.Background(), newWalletRequest())
	wantCode(t, err, codes.Unavailable)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestWalletSignupNetwork(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.9": "192.0.2.9", "::ffff:192.0.2.9": "192.0.2.9", "2001:db8:1:2:3::5": "2001:db8:1:2::/64",
		"": "unknown", "not-an-address": "unknown",
	} {
		if got := walletSignupNetwork(in); got != want {
			t.Errorf("walletSignupNetwork(%q) = %q, want %q", in, got, want)
		}
	}
}

// Sign-ups of one network contend for one row, so the database can abort one
// of them. The abort changed nothing, and the sign-up is counted once.
func TestWalletSignupBudgetSurvivesAnAbortedStatement(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	const network = "192.0.2.0"
	aborted := &pq.Error{Code: "40P01", Message: "deadlock detected"}

	mock.ExpectExec("TakeWalletSignup").WillReturnError(aborted)
	expectWalletSignupTaken(mock, network, 1)
	if err := s.takeWalletSignup(t.Context(), network); err != nil {
		t.Errorf("take after an aborted statement: %v", err)
	}

	mock.ExpectExec("ReturnWalletSignup").WillReturnError(aborted)
	mock.ExpectExec("ReturnWalletSignup").WillReturnResult(sqlmock.NewResult(0, 1))
	s.returnWalletSignup(t.Context(), network)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
