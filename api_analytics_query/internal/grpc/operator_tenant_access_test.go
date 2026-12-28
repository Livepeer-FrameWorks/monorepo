package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A platform-operator session reads the status of any tenant's stream. Every
// other credential, an operator's delegated API token included, reads its own.
func TestGetStreamsStatusAdmitsOperatorsToAnyTenant(t *testing.T) {
	const own, other = "5eed0001-7a11-4e5e-8001-5eed00000001", "5eed0002-7a11-4e5e-8001-5eed00000002"
	caller := func(authType string, operator bool) context.Context {
		ctx := context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, authType), ctxkeys.KeyTenantID, own)
		return context.WithValue(context.WithValue(ctx, ctxkeys.KeyUserID, "user-1"), ctxkeys.KeyPlatformOperator, operator)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	server := &PeriscopeServer{clickhouse: db, logger: logging.NewLogger()}
	request := &periscopepb.GetStreamsStatusRequest{TenantId: other, StreamIds: []string{"stream-1"}}
	for name, ctx := range map[string]context.Context{"tenant session": caller("jwt", false), "operator API token": caller("api_token", true)} {
		if _, refusal := server.GetStreamsStatus(ctx, request); status.Code(refusal) != codes.PermissionDenied {
			t.Fatalf("%s: err = %v, want PermissionDenied", name, refusal)
		}
	}
	mock.ExpectQuery("FROM stream_state_current").WithArgs(other, "stream-1").WillReturnRows(sqlmock.NewRows([]string{"stream_id"}))
	response, err := server.GetStreamsStatus(caller("jwt", true), request)
	if err != nil || response.GetStatuses()["stream-1"] == nil {
		t.Fatalf("operator session: %v, %v", response, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
