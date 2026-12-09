package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/control"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRefinalizeDVRRefusesNonOperatorsBeforeTouchingTheDatabase(t *testing.T) {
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
			_, err = server.RefinalizeDVR(tc.ctx, &foghornpb.RefinalizeDVRRequest{DvrHash: "dvr-1"})
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("got %v, want PermissionDenied", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRefinalizeDVRRequiresAKnownHash(t *testing.T) {
	server := NewFoghornGRPCServer(nil, logging.NewLogger(), nil, nil, nil, nil, nil, nil)
	if _, err := server.RefinalizeDVR(diagnoseCtx("jwt", "user-op", true), &foghornpb.RefinalizeDVRRequest{DvrHash: " "}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("blank hash: got %v, want InvalidArgument", err)
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	mock.ExpectQuery("GetDVROwnerTenant").WithArgs("dvr-missing").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))
	server = NewFoghornGRPCServer(db, logging.NewLogger(), nil, nil, nil, nil, nil, nil)
	if _, err := server.RefinalizeDVR(diagnoseCtx("jwt", "user-op", true), &foghornpb.RefinalizeDVRRequest{DvrHash: "dvr-missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown hash: got %v, want NotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A recording the repair transition does not claim (here one that already
// completed) is refused with its current status and left unchanged.
func TestRefinalizeDVRRefusesARecordingThatIsNotRepairable(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	prevControlDB := control.GetDB()
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(prevControlDB) })
	const tenant = "7a1e0000-0000-4000-8000-000000000001"
	mock.ExpectQuery("GetDVROwnerTenant").WithArgs("dvr-done").WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow(tenant))
	mock.ExpectQuery("GetDVRReportAuthorization").WithArgs("dvr-done", tenant).
		WillReturnRows(sqlmock.NewRows([]string{"status", "dispatch_node"}).AddRow("completed", "node-1"))
	mock.ExpectQuery("ReclaimRepairableFailedDVR").WithArgs("dvr-done", tenant, "no playable segments").
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "ended_at_ms", "retain_stop_obligation"}))
	mock.ExpectQuery("GetDVRArtifactStatus").WithArgs("dvr-done").WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("completed"))

	server := NewFoghornGRPCServer(db, logging.NewLogger(), nil, nil, nil, nil, nil, nil)
	_, err = server.RefinalizeDVR(diagnoseCtx("jwt", "user-op", true), &foghornpb.RefinalizeDVRRequest{DvrHash: "dvr-done"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v, want FailedPrecondition", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
