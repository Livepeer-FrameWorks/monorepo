package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The read spans every tenant, so only a service call or a platform-operator
// session may make it, and a refused caller never reaches ClickHouse.
func TestGetPlatformSignalsAdmitsOnlyServiceAndOperators(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("platform-signals-test")}
	jwt := func(operator bool) context.Context {
		ctx := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-1"), ctxkeys.KeyTenantID, "5eed0001-7a11-4e5e-8001-5eed00000001")
		return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
	}
	for name, ctx := range map[string]context.Context{
		"no auth":    t.Context(),
		"tenant jwt": jwt(false),
		"api token":  context.WithValue(t.Context(), ctxkeys.KeyAuthType, "api_token"),
	} {
		if _, err := server.GetPlatformSignals(ctx, &periscopepb.GetPlatformSignalsRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	now := time.Now()
	for name, req := range map[string]*periscopepb.GetPlatformSignalsRequest{
		"inverted window": {Since: timestamppb.New(now), Until: timestamppb.New(now.Add(-time.Hour))},
		"window too long": {Since: timestamppb.New(now.Add(-100 * 24 * time.Hour)), Until: timestamppb.New(now)},
		"bad tenant":      {SignupTenantIds: []string{"not-a-uuid"}},
	} {
		if _, err := server.GetPlatformSignals(jwt(true), req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a refused request reached ClickHouse: %v", err)
	}
}

func TestGetPlatformSignalsMergesTenantReadsAndSplitsLists(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("platform-signals-test")}
	const tenantA, tenantB = "5eed0001-7a11-4e5e-8001-5eed0000000a", "5eed0001-7a11-4e5e-8001-5eed0000000b"
	until := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	since := until.Add(-24 * time.Hour)
	at := since.Add(time.Hour)

	mock.ExpectQuery("FROM periscope.stream_runtime_hourly").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "s"}).AddRow(tenantB, uint64(7200)))
	mock.ExpectQuery("FROM periscope.tenant_usage_hourly").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "b"}).AddRow(tenantA, uint64(1<<30)))
	mock.ExpectQuery("FROM periscope.processing_hourly").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "l", "o"}).AddRow(tenantB, 90.5, 12.0))
	mock.ExpectQuery("FROM periscope.api_usage_hourly").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "r", "e", "d", "c"}).AddRow(tenantA, uint64(100), uint64(60), uint64(5000), uint64(900)))
	mock.ExpectQuery("FROM periscope.api_requests").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "nf", "fb", "ia", "ua"}).AddRow(tenantA, uint64(45), uint64(8), uint64(3), uint64(1)))
	mock.ExpectQuery("FROM periscope.artifact_events").WithArgs(since, until).
		WillReturnRows(sqlmock.NewRows([]string{"t", "f"}).AddRow(tenantB, uint64(2)))
	mock.ExpectQuery("FROM periscope.stream_sessions_anomalous").WithArgs(since.UnixMilli(), until.UnixMilli()).
		WillReturnRows(sqlmock.NewRows([]string{"t", "n"}).AddRow(tenantB, uint64(3)))
	mock.ExpectQuery("HAVING tenants >= 2").WithArgs(since, until, 2).
		WillReturnRows(sqlmock.NewRows([]string{"h", "n", "ids", "s", "cc"}).
			AddRow("203.0.113.7", uint64(2), tenantA+","+tenantB, uint64(5), "DE,NL").
			AddRow("198.51.100.1", uint64(2), tenantA+","+tenantB, uint64(2), ""))
	mock.ExpectQuery("auth_registered").WithArgs(tenantA).
		WillReturnRows(sqlmock.NewRows([]string{"t", "ip", "at"}).AddRow(tenantA, "203.0.113.0/24", at))
	mock.ExpectQuery("tenant_id IN").WithArgs(since, until, tenantA).
		WillReturnRows(sqlmock.NewRows([]string{"t", "first", "n", "hosts", "cc"}).AddRow(tenantA, at.Add(5*time.Minute), uint64(4), "203.0.113.7", "NL"))
	mock.ExpectQuery("auth_login_failed").WithArgs(since, until, 2).
		WillReturnRows(sqlmock.NewRows([]string{"ip", "f", "a", "t", "r", "last"}).AddRow("192.0.2.0/24", uint64(40), uint64(12), uint64(9), "account_inactive,invalid_credentials", at))
	mock.ExpectQuery("FROM periscope.api_auth_failures").WithArgs(since, until, 2).
		WillReturnRows(sqlmock.NewRows([]string{"p", "s", "r", "n", "first", "last"}).
			AddRow("198.51.100.0/24", "/graphql", "rate_limited", uint64(900), at, at.Add(time.Hour)).
			AddRow("192.0.2.0/24", "/auth/login", "invalid_credential", uint64(30), at, at))
	mock.ExpectQuery("FROM periscope.ingest_refusals").WithArgs(since, until, 2).
		WillReturnRows(sqlmock.NewRows([]string{"p", "proto", "r", "n", "tenants", "first", "last"}).
			AddRow("203.0.113.0/24", "RTMP", "invalid_stream_key", uint64(70), "", at, at.Add(time.Minute)))
	mock.ExpectQuery("groupUniqArrayArray").WithArgs(since, until, 2).
		WillReturnRows(sqlmock.NewRows([]string{"t", "op", "nf", "fb", "h", "c"}).
			AddRow(tenantA, "streamKeys", uint64(0), uint64(200), uint64(22), uint64(1)).
			AddRow(tenantB, "stream", uint64(5), uint64(0), uint64(1), uint64(2)))

	resp, err := server.GetPlatformSignals(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"), &periscopepb.GetPlatformSignalsRequest{
		Since: timestamppb.New(since), Until: timestamppb.New(until), SignupTenantIds: []string{tenantA}, Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(resp.GetTenants()) != 1 || !resp.GetTenantsTruncated() || resp.GetTenants()[0].GetTenantId() != tenantA {
		t.Fatalf("tenants = %v truncated=%v, want the first tenant by ID", resp.GetTenants(), resp.GetTenantsTruncated())
	}
	if a := resp.GetTenants()[0]; a.GetEgressBytes() != 1<<30 || a.GetApiErrors() != 60 || a.GetApiDurationMs() != 5000 || a.GetApiComplexity() != 900 ||
		a.GetApiNotFound() != 45 || a.GetApiForbidden() != 8 || a.GetApiInvalidArgument() != 3 || a.GetApiUnauthenticated() != 1 {
		t.Fatalf("tenant A = %v", a)
	}
	if len(resp.GetSharedPublishers()) != 1 || !resp.GetSharedPublishersTruncated() {
		t.Fatalf("shared publishers = %v", resp.GetSharedPublishers())
	}
	if p := resp.GetSharedPublishers()[0]; len(p.GetTenantIds()) != 2 || len(p.GetCountryCodes()) != 2 || p.GetStarts() != 5 {
		t.Fatalf("shared publisher = %v", p)
	}
	if len(resp.GetSignups()) != 1 {
		t.Fatalf("signups = %v", resp.GetSignups())
	}
	if s := resp.GetSignups()[0]; s.GetIpBucket() != "203.0.113.0/24" || s.GetIngestStarts() != 4 || !s.GetFirstIngestAt().AsTime().Equal(at.Add(5*time.Minute)) || len(s.GetSourceAddresses()) != 1 {
		t.Fatalf("signup = %v", s)
	}
	if len(resp.GetAuthFailures()) != 1 || len(resp.GetAuthFailures()[0].GetReasons()) != 2 || resp.GetAuthFailures()[0].GetAccounts() != 12 {
		t.Fatalf("auth failures = %v", resp.GetAuthFailures())
	}
	if len(resp.GetApiAuthFailures()) != 1 || !resp.GetApiAuthFailuresTruncated() {
		t.Fatalf("API auth failures = %v truncated=%v", resp.GetApiAuthFailures(), resp.GetApiAuthFailuresTruncated())
	}
	if f := resp.GetApiAuthFailures()[0]; f.GetIpPrefix() != "198.51.100.0/24" || f.GetSurface() != "/graphql" || f.GetReason() != "rate_limited" ||
		f.GetFailures() != 900 || !f.GetFirstAt().AsTime().Equal(at) || !f.GetLastAt().AsTime().Equal(at.Add(time.Hour)) {
		t.Fatalf("API auth failure = %v", f)
	}
	if len(resp.GetIngestRefusals()) != 1 || resp.GetIngestRefusalsTruncated() {
		t.Fatalf("ingest refusals = %v", resp.GetIngestRefusals())
	}
	if len(resp.GetApiRefusalOperations()) != 1 || !resp.GetApiRefusalOperationsTruncated() {
		t.Fatalf("API refusal operations = %v truncated=%v", resp.GetApiRefusalOperations(), resp.GetApiRefusalOperationsTruncated())
	}
	if o := resp.GetApiRefusalOperations()[0]; o.GetTenantId() != tenantA || o.GetOperation() != "streamKeys" || o.GetForbidden() != 200 ||
		o.GetActiveHours() != 22 || o.GetCallers() != 1 {
		t.Fatalf("API refusal operation = %v", o)
	}
	if r := resp.GetIngestRefusals()[0]; r.GetIpPrefix() != "203.0.113.0/24" || r.GetProtocol() != "RTMP" || r.GetReason() != "invalid_stream_key" ||
		r.GetRefusals() != 70 || len(r.GetTenantIds()) != 0 {
		t.Fatalf("ingest refusal = %v", r)
	}
}
