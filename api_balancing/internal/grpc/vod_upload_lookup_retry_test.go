package grpc

import (
	"context"
	"database/sql"
	"testing"

	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/yugabyte/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// YugabyteDB fails a read with 40001 while a schema change reaches its tserver.
func TestVodUploadLookupsReplaySchemaVersionMismatch(t *testing.T) {
	const tenantID, uploadID = "00000000-0000-0000-0000-000000000001", "up-1"
	for name, call := range map[string]func(context.Context, *FoghornGRPCServer) error{
		"status": func(ctx context.Context, srv *FoghornGRPCServer) error {
			_, err := srv.GetVodUploadStatus(ctx, &sharedpb.GetVodUploadStatusRequest{TenantId: tenantID, UploadId: uploadID})
			return err
		},
		"complete": func(ctx context.Context, srv *FoghornGRPCServer) error {
			_, err := srv.CompleteVodUpload(ctx, &sharedpb.CompleteVodUploadRequest{
				TenantId: tenantID, UploadId: uploadID, Parts: []*sharedpb.VodCompletedPart{{PartNumber: 1, Etag: "etag"}},
			})
			return err
		},
		"abort": func(ctx context.Context, srv *FoghornGRPCServer) error {
			_, err := srv.AbortVodUpload(ctx, &sharedpb.AbortVodUploadRequest{TenantId: tenantID, UploadId: uploadID})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, mock, cleanup := newStatusServer(t, &fakeVodS3Client{})
			defer cleanup()
			mock.ExpectQuery(`FROM foghorn\.`).WillReturnError(&pgconn.PgError{Code: "40001", Message: "schema version mismatch for table"})
			mock.ExpectQuery(`FROM foghorn\.`).WillReturnError(sql.ErrNoRows)
			if err := call(t.Context(), srv); status.Code(err) != codes.NotFound {
				t.Fatalf("err = %v, want NotFound from the replayed lookup", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
