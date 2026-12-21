package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

const (
	containedTenantID = "10000000-0000-4000-8000-000000000001"
	containedTargetID = "10000000-0000-4000-8000-000000000002"
	containedStreamID = "10000000-0000-4000-8000-000000000003"
)

func expectNoPlatformOperator(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("CountActivePlatformOperators").WithArgs(containedTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
}

func containmentCalls(s *CommodoreServer) map[string]func(context.Context, string, string, string) (*commodorepb.AdminTenantContainmentResult, error) {
	target := func(call func(context.Context, *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error)) func(context.Context, string, string, string) (*commodorepb.AdminTenantContainmentResult, error) {
		return func(ctx context.Context, tenant, id, reason string) (*commodorepb.AdminTenantContainmentResult, error) {
			return call(ctx, &commodorepb.AdminTenantContainmentRequest{TenantId: tenant, TargetId: id, Reason: reason})
		}
	}
	return map[string]func(context.Context, string, string, string) (*commodorepb.AdminTenantContainmentResult, error){
		"api token":   target(s.AdminRevokeTenantAPIToken),
		"signing key": target(s.AdminRevokeTenantSigningKey),
		"push target": target(s.AdminDisableTenantPushTarget),
		"sessions": func(ctx context.Context, tenant, _, reason string) (*commodorepb.AdminTenantContainmentResult, error) {
			return s.AdminRevokeTenantSessions(ctx, &commodorepb.AdminRevokeTenantSessionsRequest{TenantId: tenant, Reason: reason})
		},
	}
}

func TestContainmentCallsNeedOperatorTenantAndReason(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	op := operatorJWTContext()
	for name, call := range containmentCalls(s) {
		t.Run(name, func(t *testing.T) {
			for _, caller := range []context.Context{
				ctxAs("u1", containedTenantID, "owner"),
				context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "api_token"),
				context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service"),
			} {
				_, err := call(caller, containedTenantID, containedTargetID, "abuse")
				wantCode(t, err, codes.PermissionDenied)
			}
			_, err := call(op, "not-a-uuid", containedTargetID, "abuse")
			wantCode(t, err, codes.InvalidArgument)
			_, err = call(op, containedTenantID, containedTargetID, "  ")
			wantCode(t, err, codes.InvalidArgument)
			if name != "sessions" {
				_, err = call(op, containedTenantID, "not-a-uuid", "abuse")
				wantCode(t, err, codes.InvalidArgument)
			}
		})
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestContainmentRefusesProtectedTenants(t *testing.T) {
	for _, protection := range []string{protectedSystemTenant, protectedPlatformOperator} {
		s, mock, done := newMockServer(t)
		defer done()
		if protection == protectedSystemTenant {
			s.systemTenantID = uuid.MustParse(containedTenantID)
		}
		for name, call := range containmentCalls(s) {
			if name != "signing key" {
				mock.ExpectBegin()
			}
			if protection == protectedPlatformOperator {
				mock.ExpectQuery("CountActivePlatformOperators").WithArgs(containedTenantID).
					WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			}
			if name != "signing key" {
				mock.ExpectRollback()
			}
			if _, err := call(operatorJWTContext(), containedTenantID, containedTargetID, "abuse"); err == nil {
				t.Fatalf("%s: a tenant protected as %s was changed", name, protection)
			} else {
				wantCode(t, err, codes.FailedPrecondition)
			}
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdminRevokeTenantAPITokenEmitsTheTenantsOwnEvents(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	wakes := 0
	s.domainEventsCommitted = func() { wakes++ }
	revoke := func(wasActive bool) *commodorepb.AdminTenantContainmentResult {
		t.Helper()
		mock.ExpectBegin()
		expectNoPlatformOperator(mock)
		mock.ExpectQuery("UPDATE commodore.api_tokens").WithArgs(containedTargetID, "op-user", true, containedTenantID).
			WillReturnRows(sqlmock.NewRows([]string{"token_name", "was_active"}).AddRow("ci", wasActive))
		if wasActive {
			expectDualEventInsert(mock, "api_token.revoked", eventTokenRevoked)
			mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(containedTenantID, "op-user", containedTargetID, "api_token_revoked", "abuse").
				WillReturnResult(sqlmock.NewResult(0, 1))
		}
		mock.ExpectCommit()
		result, err := s.AdminRevokeTenantAPIToken(operatorJWTContext(), &commodorepb.AdminTenantContainmentRequest{TenantId: containedTenantID, TargetId: containedTargetID, Reason: "abuse"})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if !revoke(true).GetChanged() || wakes != 1 {
		t.Fatalf("revocation was not reported as a change, or woke the event relay %d times", wakes)
	}
	if revoke(false).GetChanged() {
		t.Fatal("a repeated revocation was reported as a change")
	}

	mock.ExpectBegin()
	expectNoPlatformOperator(mock)
	mock.ExpectQuery("UPDATE commodore.api_tokens").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	_, err := s.AdminRevokeTenantAPIToken(operatorJWTContext(), &commodorepb.AdminTenantContainmentRequest{TenantId: containedTenantID, TargetId: containedTargetID, Reason: "abuse"})
	wantCode(t, err, codes.NotFound)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminRevokeTenantSigningKeyQueuesInvalidation(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	now := time.Now()
	columns := []string{"id", "kid", "name", "algorithm", "public_key_pem", "status", "created_at", "last_used_at", "revoked_at"}
	request := &commodorepb.AdminTenantContainmentRequest{TenantId: containedTenantID, TargetId: containedTargetID, Reason: "abuse"}
	expectNoPlatformOperator(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("RevokeSigningKey").WithArgs(containedTargetID, containedTenantID).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(containedTargetID, "kid-1", "player", "ES256", "pem", "revoked", now, nil, now))
	mock.ExpectQuery("EnqueueInvalidation").WithArgs(containedTenantID, "key_revoked", "[]").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("outbox-1"))
	mock.ExpectExec("InsertSigningKeyAudit").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(containedTenantID, "op-user", containedTargetID, "signing_key_revoked", "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	// Without a cell route the invalidation stays queued for the worker.
	mock.ExpectExec("FailInvalidation").WillReturnResult(sqlmock.NewResult(0, 1))
	result, err := s.AdminRevokeTenantSigningKey(operatorJWTContext(), request)
	if err != nil || !result.GetChanged() {
		t.Fatalf("result=%v err=%v", result, err)
	}

	expectNoPlatformOperator(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("RevokeSigningKey").WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	mock.ExpectQuery("GetSigningKey").WithArgs(containedTargetID, containedTenantID).
		WillReturnRows(sqlmock.NewRows(columns).AddRow(containedTargetID, "kid-1", "player", "ES256", "pem", "revoked", now, nil, now))
	if result, err = s.AdminRevokeTenantSigningKey(operatorJWTContext(), request); err != nil || result.GetChanged() {
		t.Fatalf("repeated: result=%v err=%v", result, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The target's URI cannot be decrypted here, which must not keep it enabled.
func TestAdminDisableTenantPushTargetNeedsNoDecryption(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	now := time.Now()
	request := &commodorepb.AdminTenantContainmentRequest{TenantId: containedTenantID, TargetId: containedTargetID, Reason: "abuse"}
	mock.ExpectBegin()
	expectNoPlatformOperator(mock)
	mock.ExpectQuery("LockTenantPushTargetEnabled").WithArgs(containedTargetID, containedTenantID).
		WillReturnRows(sqlmock.NewRows([]string{"is_enabled"}).AddRow(true))
	mock.ExpectQuery("UpdatePushTargetFields").
		WillReturnRows(sqlmock.NewRows([]string{"id", "stream_id", "platform", "name", "target_uri", "video_choice", "is_enabled", "status", "reason_code", "last_error", "last_pushed_at", "created_at", "updated_at"}).
			AddRow(containedTargetID, containedStreamID, "custom", "relay", "unreadable", "SOURCE_VIDEO", false, "idle", "unspecified", nil, nil, now, now))
	expectDualEventInsert(mock, "stream.updated", eventStreamUpdated)
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(containedTenantID, "op-user", containedTargetID, "push_target_disabled", "abuse").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	result, err := s.AdminDisableTenantPushTarget(operatorJWTContext(), request)
	if err != nil || !result.GetChanged() {
		t.Fatalf("result=%v err=%v", result, err)
	}

	mock.ExpectBegin()
	expectNoPlatformOperator(mock)
	mock.ExpectQuery("LockTenantPushTargetEnabled").WillReturnRows(sqlmock.NewRows([]string{"is_enabled"}).AddRow(false))
	mock.ExpectCommit()
	if result, err = s.AdminDisableTenantPushTarget(operatorJWTContext(), request); err != nil || result.GetChanged() {
		t.Fatalf("repeated: result=%v err=%v", result, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
