package grpc

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/control"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A customer's session reaches none of the segment-repair RPCs, and an
// operator naming customer B for customer A's recording finds no recording:
// every read is scoped to the tenant the request names.
func TestDVRSegmentRepairKeepsCustomersApart(t *testing.T) {
	const tenantA, tenantB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	prevDB := control.GetDB()
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(prevDB) })
	server := NewFoghornGRPCServer(db, logging.NewLogger(), nil, nil, nil, nil, nil, nil)

	customer := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "user-b"), ctxkeys.KeyTenantID, tenantB)
	calls := map[string]func(context.Context, string) error{
		"plan": func(ctx context.Context, tenant string) error {
			_, err := server.PlanDVRSegmentRepair(ctx, &foghornpb.PlanDVRSegmentRepairRequest{TenantId: tenant, DvrHash: "dvra", Files: []*foghornpb.DVRSegmentRepairFile{{SegmentName: "1.ts", SizeBytes: 1}}})
			return err
		},
		"commit": func(ctx context.Context, tenant string) error {
			_, err := server.CommitDVRSegmentRepair(ctx, &foghornpb.CommitDVRSegmentRepairRequest{TenantId: tenant, DvrHash: "dvra"})
			return err
		},
		"settle": func(ctx context.Context, tenant string) error {
			_, err := server.SettleDVRSegmentRepairChapter(ctx, &foghornpb.SettleDVRSegmentRepairChapterRequest{TenantId: tenant, DvrHash: "dvra"})
			return err
		},
	}
	operator := context.WithValue(context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyUserID, "op"), ctxkeys.KeyPlatformOperator, true)
	for name, call := range calls {
		if err := call(customer, tenantA); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s: customer B's session reached customer A's recording: %v", name, err)
		}
		mock.ExpectQuery("IsTenantInactiveInCell").WithArgs(tenantB).WillReturnRows(sqlmock.NewRows([]string{"inactive"}).AddRow(false))
		mock.ExpectQuery("GetDVRSegmentRepairRecording").WithArgs("dvra", tenantB).WillReturnError(sql.ErrNoRows)
		if err := call(operator, tenantB); status.Code(err) != codes.NotFound {
			t.Fatalf("%s: customer A's recording named under customer B: %v, want NotFound", name, err)
		}
		// Named under its owner the recording is found; this cell has no
		// object store, so the repair stops there.
		mock.ExpectQuery("IsTenantInactiveInCell").WithArgs(tenantA).WillReturnRows(sqlmock.NewRows([]string{"inactive"}).AddRow(false))
		mock.ExpectQuery("GetDVRSegmentRepairRecording").WithArgs("dvra", tenantA).
			WillReturnRows(sqlmock.NewRows([]string{"status", "s3_url", "stream_internal_name", "recording_node"}).AddRow("completed", "", "live", "edge-1"))
		if err := call(operator, tenantA); status.Code(err) != codes.Unavailable {
			t.Fatalf("%s: customer A's recording under customer A: %v, want Unavailable (no object store)", name, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
