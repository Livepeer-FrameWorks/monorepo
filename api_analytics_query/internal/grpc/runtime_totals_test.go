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

// The runtime-totals diagnosis reads any tenant's sessions, so only a service
// call or a platform-operator session may make it. Tenant users, API tokens
// and operator-less sessions are refused before any read.
func TestDiagnoseStreamRuntimeTotalsAdmitsOnlyServiceAndOperators(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLoggerWithService("runtime-totals-test")}
	req := &periscopepb.DiagnoseStreamRuntimeTotalsRequest{TenantId: "5eed0001-7a11-4e5e-8001-5eed00000001", Since: timestamppb.New(time.Now().Add(-time.Hour))}

	jwt := func(operator bool) context.Context {
		ctx := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-1"), ctxkeys.KeyTenantID, req.TenantId)
		return context.WithValue(ctx, ctxkeys.KeyPlatformOperator, operator)
	}
	denied := map[string]context.Context{
		"no auth":    t.Context(),
		"tenant jwt": jwt(false),
		"api token":  context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "api_token"), ctxkeys.KeyTenantID, req.TenantId),
	}
	for name, ctx := range denied {
		if _, err := server.DiagnoseStreamRuntimeTotals(ctx, req); status.Code(err) != codes.PermissionDenied {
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
		if _, err := server.DiagnoseStreamRuntimeTotals(ctx, &periscopepb.DiagnoseStreamRuntimeTotalsRequest{TenantId: "not-a-uuid"}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("%s with a bad tenant: err = %v, want InvalidArgument", name, err)
		}
	}
}

// overlapping sessions, a ledger above the span and two keys of one ingest
// session are each counted more than once; a session alone is not.
func TestStreamRuntimeCountedMoreThanOnce(t *testing.T) {
	ms := func(seconds int64) *timestamppb.Timestamp {
		return timestamppb.New(time.Unix(1_800_000_000+seconds, 0))
	}
	sessions := []*periscopepb.StreamRuntimeSessionTotals{
		{NodeId: "n1", StreamId: "s1", SessionKey: "a", StartedAt: ms(0), EndedAt: ms(120), SpanSeconds: 120, RuntimeSeconds: 120, RuntimeWindows: 1},
		{NodeId: "n1", StreamId: "s1", SessionKey: "b", StartedAt: ms(60), EndedAt: ms(240), SpanSeconds: 180, RuntimeSeconds: 180, RuntimeWindows: 1},
		{NodeId: "n2", StreamId: "s1", SessionKey: "c", StartedAt: ms(60), EndedAt: ms(240), SpanSeconds: 180, RuntimeSeconds: 900, RuntimeWindows: 3},
		{NodeId: "n3", StreamId: "s2", SessionKey: "d", IngestSessionId: "ing", StartedAt: ms(0), EndedAt: ms(60), SpanSeconds: 60, RuntimeSeconds: 60, RuntimeWindows: 1},
		{NodeId: "n3", StreamId: "s2", SessionKey: "e", IngestSessionId: "ing", StartedAt: ms(100), EndedAt: ms(160), SpanSeconds: 60, RuntimeSeconds: 60, RuntimeWindows: 1},
		{NodeId: "n3", StreamId: "s2", SessionKey: "f", StartedAt: ms(160), EndedAt: ms(220), SpanSeconds: 60, RuntimeSeconds: 61, RuntimeWindows: 1},
	}
	markCountedMoreThanOnce(sessions)
	want := map[string][]string{
		"a": {"overlaps_session"},
		"b": {"overlaps_session"},
		"c": {"runtime_exceeds_span"},
		"d": {"shares_ingest_session"},
		"e": {"shares_ingest_session"},
		"f": nil,
	}
	for _, s := range sessions {
		got := s.GetCountedMoreThanOnce()
		if len(got) != len(want[s.SessionKey]) || (len(got) > 0 && got[0] != want[s.SessionKey][0]) {
			t.Errorf("session %s counted more than once = %v, want %v", s.SessionKey, got, want[s.SessionKey])
		}
	}
}
