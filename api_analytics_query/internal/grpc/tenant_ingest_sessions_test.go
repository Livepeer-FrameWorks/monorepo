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

// The ingest listing reads any tenant's publisher addresses, so only a
// service call or a platform-operator session may make it.
func TestListTenantIngestSessionsAdmitsOnlyServiceAndOperators(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("tenant-ingest-test")}
	req := &periscopepb.ListTenantIngestSessionsRequest{TenantId: "5eed0001-7a11-4e5e-8001-5eed00000001"}
	jwt := func(operator bool) context.Context {
		ctx := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-1"), ctxkeys.KeyTenantID, req.TenantId)
		return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
	}
	for name, ctx := range map[string]context.Context{
		"no auth":    t.Context(),
		"tenant jwt": jwt(false),
		"api token":  context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "api_token"), ctxkeys.KeyTenantID, req.TenantId),
	} {
		if _, err := server.ListTenantIngestSessions(ctx, req); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: err = %v, want PermissionDenied", name, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("a refused caller reached ClickHouse: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"service":  context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"),
		"operator": jwt(true),
	} {
		if _, err := server.ListTenantIngestSessions(ctx, &periscopepb.ListTenantIngestSessionsRequest{TenantId: "not-a-uuid"}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s with a bad tenant: err = %v, want InvalidArgument", name, err)
		}
	}
}

func TestListTenantIngestSessionsMapsRowsAndMarksTruncation(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("tenant-ingest-test")}
	const tenant = "5eed0001-7a11-4e5e-8001-5eed00000001"
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	at := since.Add(time.Hour)
	mock.ExpectQuery("FROM periscope.stream_event_log").WithArgs(tenant, since, 2).
		WillReturnRows(sqlmock.NewRows([]string{"timestamp", "stream_id", "internal_name", "node_id", "cluster_id", "protocol", "hostname", "country", "city"}).
			AddRow(at, "s1", "live_a", "edge-1", "media-1", "SRT", "203.0.113.7", "DE", "Berlin").
			AddRow(at.Add(-time.Minute), "s1", "live_a", "edge-1", "media-1", "RTMP", "203.0.113.8", "", ""))
	mock.ExpectQuery("FROM periscope.stream_sessions_final").WithArgs(tenant, since.UnixMilli(), 2).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "stream_name", "node_id", "cluster_id", "started", "ended", "reason", "down", "up"}).
			AddRow("s1", "live_a", "edge-1", "media-1", at.UnixMilli(), at.Add(time.Hour).UnixMilli(), "final", int64(9000), int64(12)))
	resp, err := server.ListTenantIngestSessions(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service"),
		&periscopepb.ListTenantIngestSessionsRequest{TenantId: tenant, Since: timestamppb.New(since), Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(resp.GetStarts()) != 1 || !resp.GetStartsTruncated() || resp.GetEndsTruncated() {
		t.Fatalf("resp = %v", resp)
	}
	if s := resp.GetStarts()[0]; s.GetSourceAddress() != "203.0.113.7" || s.GetProtocol() != "SRT" || s.GetCountryCode() != "DE" || !s.GetStartedAt().AsTime().Equal(at) {
		t.Fatalf("start = %v", s)
	}
	if e := resp.GetEnds()[0]; e.GetDownloadedBytes() != 9000 || e.GetClosedReason() != "final" || !e.GetEndedAt().AsTime().Equal(at.Add(time.Hour)) {
		t.Fatalf("end = %v", e)
	}
}
