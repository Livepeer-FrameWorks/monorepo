package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const resetTenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

func TestResetFailedDVRChaptersRefusesNonOperatorsBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"service token", diagnoseCtx("service", "", false)},
		{"service token claiming operator", diagnoseCtx("service", "user-op", true)},
		{"tenant JWT", diagnoseCtx("jwt", "user-1", false)},
		{"API token", diagnoseCtx("api_token", "user-op", true)},
		{"unauthenticated", context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			server := NewFoghornGRPCServer(db, logging.NewLogger(), nil, nil, nil, nil, nil, nil)
			_, err = server.ResetFailedDVRChapters(tc.ctx, &foghornpb.ResetFailedDVRChaptersRequest{TenantId: resetTenant, DvrHash: "dvr-1"})
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("got %v, want PermissionDenied", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestResetFailedDVRChaptersRequiresTenantAndHash(t *testing.T) {
	server := NewFoghornGRPCServer(nil, logging.NewLogger(), nil, nil, nil, nil, nil, nil)
	for _, req := range []*foghornpb.ResetFailedDVRChaptersRequest{
		{TenantId: "", DvrHash: "dvr-1"},
		{TenantId: "tenant-a", DvrHash: "dvr-1"},
		{TenantId: resetTenant, DvrHash: "  "},
	} {
		_, err := server.ResetFailedDVRChapters(diagnoseCtx("jwt", "user-op", true), req)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("request %v: got %v, want InvalidArgument", req, err)
		}
	}
}
