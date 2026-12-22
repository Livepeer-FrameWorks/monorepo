package grpc

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const hotPathTenant = "10000000-0000-4000-8000-0000000000f1"

var apiTokenContextColumns = []string{
	"id", "user_id", "tenant_id", "permissions", "email", "role", "platform_operator",
	"tenant_suspended", "user_active", "wallet_blocked", "touch_due",
}

// A token whose last_used_at is fresh validates with one statement: the token,
// its owner and the tenant's suspension come from a single read, and the
// last-used write is skipped.
func TestValidateAPITokenIsOneStatementWhenTheTouchIsNotDue(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("polled-token")).WillReturnRows(
		sqlmock.NewRows(apiTokenContextColumns).
			AddRow("token-id", "user-id", hotPathTenant, "{streams:read}", "user@example.com", "admin", true, false, true, false, false))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ValidateAPIToken(context.Background(), &commodorepb.ValidateAPITokenRequest{Token: "polled-token"})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !resp.GetValid() || resp.GetUserId() != "user-id" || resp.GetTenantId() != hotPathTenant || resp.GetTokenId() != "token-id" ||
		resp.GetEmail() != "user@example.com" || resp.GetRole() != "admin" || !resp.GetPlatformOperator() ||
		len(resp.GetPermissions()) != 1 || resp.GetPermissions()[0] != "streams:read" {
		t.Fatalf("response = %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A due touch writes last_used_at fenced on the token's tenant.
func TestValidateAPITokenTouchesWhenDue(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("idle-token")).WillReturnRows(
		sqlmock.NewRows(apiTokenContextColumns).
			AddRow("token-id", "user-id", hotPathTenant, "{streams:read}", "user@example.com", "admin", false, false, true, false, true))
	mock.ExpectExec("UPDATE commodore.api_tokens").WithArgs("token-id", hotPathTenant).WillReturnResult(sqlmock.NewResult(0, 1))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ValidateAPIToken(context.Background(), &commodorepb.ValidateAPITokenRequest{Token: "idle-token"})
	if err != nil || !resp.GetValid() {
		t.Fatalf("validate = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func delegatedTenantContext(tenantID string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "api_token")
	return context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
}

func runDelegated(t *testing.T, server *CommodoreServer, ctx context.Context) error {
	t.Helper()
	_, err := server.refuseSuspendedDelegation(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/test"}, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	return err
}

// Delegated calls of one tenant share a suspension read, and a tenant-cache
// invalidation makes the next call read the database again, so a suspension
// recorded meanwhile refuses that call at once.
func TestDelegatedCallsShareASuspensionReadUntilInvalidated(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("FROM commodore.tenant_account_states").WithArgs(hotPathTenant).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	ctx := delegatedTenantContext(hotPathTenant)
	for call := 1; call <= 3; call++ {
		if err := runDelegated(t, server, ctx); err != nil {
			t.Fatalf("delegated call %d: %v", call, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	// Purser's invalidation clears the entry before it fans out; the fan-out
	// itself fails here because no cell inventory is configured.
	mock.ExpectQuery("FROM commodore.tenant_account_states").WithArgs(hotPathTenant).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	service := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	_, _ = server.InvalidateTenantCache(service, &foghorncontrolpb.InvalidateTenantCacheRequest{TenantId: hotPathTenant, Reason: "test"})
	if err := runDelegated(t, server, ctx); !grpcutil.IsAccountSuspended(grpcutil.SanitizeError(err)) {
		t.Fatalf("delegated call after invalidation = %v, want ACCOUNT_SUSPENDED", err)
	}
}

// ValidateAPIToken has just read the tenant's suspension, so the delegated
// call Bridge makes next reads nothing more.
func TestValidateAPITokenPrimesTheDelegatedSuspensionRead(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("primed-token")).WillReturnRows(
		sqlmock.NewRows(apiTokenContextColumns).
			AddRow("token-id", "user-id", hotPathTenant, "{streams:read}", "user@example.com", "admin", false, false, true, false, false))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	if _, err := server.ValidateAPIToken(context.Background(), &commodorepb.ValidateAPITokenRequest{Token: "primed-token"}); err != nil {
		t.Fatal(err)
	}
	if err := runDelegated(t, server, delegatedTenantContext(hotPathTenant)); err != nil {
		t.Fatalf("delegated call: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A suspended tenant's token is refused as a deactivated account even when the
// owner's own row is active.
func TestValidateAPITokenRefusesASuspendedTenant(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM commodore.api_tokens").WithArgs(hashToken("suspended-token")).WillReturnRows(
		sqlmock.NewRows(apiTokenContextColumns).
			AddRow("token-id", "user-id", hotPathTenant, "{streams:read}", "user@example.com", "admin", false, true, true, false, false))

	server := &CommodoreServer{db: db, logger: logrus.New()}
	resp, err := server.ValidateAPIToken(context.Background(), &commodorepb.ValidateAPITokenRequest{Token: "suspended-token"})
	if err != nil || resp.GetValid() || !resp.GetAccountDeactivated() || resp.GetUserDeactivated() || resp.GetUserId() != "" {
		t.Fatalf("validate = %+v, %v; want invalid with account_deactivated", resp, err)
	}
	if err := runDelegated(t, server, delegatedTenantContext(hotPathTenant)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("delegated call = %v, want PermissionDenied from the primed state", err)
	}
}

// A caller that went away is answered Canceled and logged at debug; a real
// database failure still answers with a server error logged at error.
func TestTokenAndDelegationReadsClassifyCallerCancellation(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	type run func(server *CommodoreServer, ctx context.Context) error
	validate := func(server *CommodoreServer, ctx context.Context) error {
		_, err := server.ValidateAPIToken(ctx, &commodorepb.ValidateAPITokenRequest{Token: "any-token"})
		return err
	}
	delegated := func(server *CommodoreServer, ctx context.Context) error {
		_, err := server.refuseSuspendedDelegation(context.WithValue(context.WithValue(ctx, ctxkeys.KeyAuthType, "api_token"), ctxkeys.KeyTenantID, hotPathTenant),
			nil, &grpc.UnaryServerInfo{FullMethod: "/test"}, func(context.Context, any) (any, error) { return "ok", nil })
		return err
	}
	cases := []struct {
		name      string
		run       run
		ctx       context.Context
		dbErr     error
		wantCode  codes.Code
		wantLevel logrus.Level
	}{
		{"validate, canceled context", validate, canceledCtx, errors.New("pq: canceling statement due to user request"), codes.Canceled, logrus.DebugLevel},
		{"validate, bare context error", validate, context.Background(), context.Canceled, codes.Canceled, logrus.DebugLevel},
		{"validate, database fault", validate, context.Background(), errors.New("connection refused"), codes.Internal, logrus.ErrorLevel},
		{"delegation, canceled context", delegated, canceledCtx, errors.New("driver: bad connection"), codes.Canceled, logrus.DebugLevel},
		{"delegation, database fault", delegated, context.Background(), errors.New("connection refused"), codes.Unavailable, logrus.ErrorLevel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery("SELECT").WillReturnError(tc.dbErr)
			logger, logs := logtest.NewNullLogger()
			logger.SetLevel(logrus.DebugLevel)
			server := &CommodoreServer{db: db, logger: logger}
			if got := status.Code(tc.run(server, tc.ctx)); got != tc.wantCode {
				t.Fatalf("code = %s, want %s", got, tc.wantCode)
			}
			entry := logs.LastEntry()
			if entry == nil || entry.Level != tc.wantLevel {
				t.Fatalf("log = %+v, want one at %s", entry, tc.wantLevel)
			}
		})
	}
}
