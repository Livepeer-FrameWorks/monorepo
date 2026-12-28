package grpc

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/protobuf/proto"
)

type registeredRetentionFake struct {
	commodoreIngestFake
	days *int32
}

func (f *registeredRetentionFake) RegisterDVR(context.Context, *commodorepb.RegisterDVRRequest) (*commodorepb.RegisterDVRResponse, error) {
	return &commodorepb.RegisterDVRResponse{
		DvrHash: "recording", InternalName: "recording-name", StreamId: "20000000-0000-0000-0000-000000000001",
		RecordingRetentionDays: f.days,
	}, nil
}

// An automatic start carries only the plan's policy. The retention stored on
// the recording is the one Commodore resolves for the stream at registration;
// without it the start request can prove no more than the plan's cap, and a
// recording whose retention is unknown gets no expiry. Stored 0 keeps forever.
func TestStartDVRStoresTheRegisteredRetentionChoice(t *testing.T) {
	const tenant = "10000000-0000-0000-0000-000000000001"
	for name, tc := range map[string]struct {
		registered, policy *int32
		want               int32
	}{
		"registered keep forever, uncapped plan":  {proto.Int32(0), nil, 0},
		"registered choice, uncapped plan":        {proto.Int32(90), nil, 90},
		"registered choice wins over plan cap":    {proto.Int32(3), proto.Int32(30), 3},
		"no registered choice, capped plan":       {nil, proto.Int32(7), 7},
		"no registered choice, nothing is proven": {nil, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			startCommodoreIngestFake(t, &registeredRetentionFake{days: tc.registered})
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			seedRecordingNode(t, sm, "source", "10.1.2.3", "source-cluster", false)
			seedRecordingNode(t, sm, "storage", "10.9.9.9", "dest-cluster", true)
			t.Cleanup(control.SetupTestRegistry("storage", &fakeControlStream{}))
			previousRegistry := control.StreamRegistryInstance
			control.SetStreamRegistry(nil)
			t.Cleanup(func() { control.SetStreamRegistry(previousRegistry) })
			authority := relayAuthorityDB(t)
			for range 2 {
				authority.ExpectQuery("GetLocalTenantSourceAuthority").WillReturnRows(relayAuthorityRows(t, tenant, "owner"))
			}
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			anyArg := sqlmock.AnyArg()
			mock.ExpectQuery("FindActiveDVRForStream").WillReturnError(sql.ErrNoRows)
			mock.ExpectBegin()
			mock.ExpectExec("AcquireDVRStartLock").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("FindDVRStartRaceWinner").WillReturnError(sql.ErrNoRows)
			mock.ExpectExec("InsertRequestedDVRArtifact").
				WithArgs(anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, anyArg, tc.want, anyArg, anyArg, anyArg).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
			mock.ExpectExec("MarkDVRStarting").WillReturnResult(sqlmock.NewResult(0, 1))
			lb := balancer.NewLoadBalancer(logging.NewLogger())
			lb.SetClusterAccessAuthorizer(func(string, string) bool { return true })
			server := NewFoghornGRPCServer(database, logging.NewLogger(), lb, nil, nil, nil, nil, nil)

			policy := &sharedpb.DVRPolicy{DefaultWindowSeconds: 1800, MaxWindowSeconds: 3600, RecordingRetentionDays: tc.policy}
			if _, err := server.StartDVRWithSourceHint(t.Context(), &sharedpb.StartDVRRequest{TenantId: tenant, InternalName: "stream", DvrPolicy: policy}, "source"); err != nil {
				t.Errorf("start refused: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("stored retention, want %d: %v", tc.want, err)
			}
		})
	}
}

// A clip or upload whose retention Commodore did not resolve is not given the
// system default: nothing shows the customer did not choose to keep it.
func TestArtifactRetentionWithoutAChoiceSetsNoExpiry(t *testing.T) {
	if got := resolveArtifactInitialRetention(t.Context(), nil, "tenant", nil, logging.NewLogger()); got.Valid {
		t.Fatalf("unknown retention expires at %v", got.Time)
	}
}

// The customer's own date decides over the days sent beside it, which only
// round the same horizon.
func TestClipRetentionIsTheRequestedDate(t *testing.T) {
	s := &FoghornGRPCServer{logger: logging.NewLogger()}
	at := time.Now().Add(36 * time.Hour).Truncate(time.Second)
	got := s.clipRetentionUntil(t.Context(), &sharedpb.CreateClipRequest{TenantId: "tenant", ExpiresAt: proto.Int64(at.Unix()), RetentionDays: proto.Int32(2)})
	if !got.Valid || !got.Time.Equal(at) {
		t.Fatalf("clip expires at %v, want %v", got, at)
	}
	if got = s.clipRetentionUntil(t.Context(), &sharedpb.CreateClipRequest{TenantId: "tenant", RetentionDays: proto.Int32(0)}); got.Valid {
		t.Fatalf("a clip to keep expires at %v", got.Time)
	}
}
