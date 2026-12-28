package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Every recording start registers here with its stream, whoever started it, so
// the registration names the retention the customer chose for that stream.
func TestRegisterDVRResolvesTheStreamsRetentionChoice(t *testing.T) {
	const tenant, stream = "t1", "stream-uuid-1"
	unavailable := status.Error(codes.Unavailable, "billing temporarily unavailable")
	for name, tc := range map[string]struct {
		stream, account any
		plan            int32
		billingErr      error
		policyErr       error
		want            *int32
	}{
		"account keeps forever":             {account: int32(0), want: proto.Int32(0)},
		"account sets ninety days":          {account: int32(90), want: proto.Int32(90)},
		"stream keeps forever":              {stream: int32(0), account: int32(7), want: proto.Int32(0)},
		"stream override is shorter":        {stream: int32(3), account: int32(0), want: proto.Int32(3)},
		"plan cap bounds keep forever":      {account: int32(0), plan: 7, want: proto.Int32(7)},
		"plan cap bounds a stream override": {stream: int32(90), plan: 30, want: proto.Int32(30)},
		"no choice is the system default":   {want: proto.Int32(30)},
		"unknown plan resolves nothing":     {account: int32(0), billingErr: unavailable},
		"unread choice resolves nothing":    {policyErr: errors.New("policy read failed")},
	} {
		t.Run(name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			s.purserClient = startPurserEntitlementFake(t, &purserEntitlementFake{
				billingStatus: func(context.Context, *purserpb.GetTenantBillingStatusRequest) (*purserpb.GetTenantBillingStatusResponse, error) {
					if tc.billingErr != nil {
						return nil, tc.billingErr
					}
					return &purserpb.GetTenantBillingStatusResponse{BillingModel: "postpaid", RecordingRetentionDays: tc.plan}, nil
				},
			})
			expectUniqueArtifactIdentifiers(mock)
			mock.ExpectQuery("GetStreamIDForDVRRegistration").WithArgs("live+stream1", tenant).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(stream))
			if tc.billingErr == nil {
				mock.ExpectQuery("GetStreamRetentionOverrides").WithArgs(stream, tenant).
					WillReturnRows(sqlmock.NewRows([]string{"stream_id", "dvr_retention_days_override", "clip_retention_days_override"}).AddRow(stream, tc.stream, nil))
				if tc.stream == nil {
					policy := mock.ExpectQuery("GetTenantMediaRetentionPolicy").WithArgs(tenant)
					switch {
					case tc.policyErr != nil:
						policy.WillReturnError(tc.policyErr)
					case tc.account == nil:
						policy.WillReturnError(sql.ErrNoRows)
					default:
						policy.WillReturnRows(sqlmock.NewRows([]string{"default_vod_retention_days", "default_dvr_retention_days", "default_clip_retention_days", "updated_by", "updated_at", "keep_vod_originals"}).
							AddRow(nil, tc.account, nil, "", time.Now(), nil))
					}
				}
			}
			mock.ExpectBegin()
			mock.ExpectQuery(`FROM commodore\.streams WHERE id = .* FOR UPDATE`).WithArgs(stream, tenant).
				WillReturnRows(sqlmock.NewRows([]string{"live"}).AddRow(true))
			mock.ExpectExec("INSERT INTO commodore.dvr_recordings").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("INSERT INTO commodore.artifact_creation_intents").
				WillReturnRows(sqlmock.NewRows([]string{"request_id"}).AddRow("00000000-0000-0000-0000-0000000000d1"))
			expectLegacyEventInsert(mock, eventArtifactRegistered)
			mock.ExpectCommit()

			resp, err := s.RegisterDVR(serviceCtx(), &commodorepb.RegisterDVRRequest{
				TenantId: tenant, UserId: "u1", StreamInternalName: "live+stream1", OriginClusterId: "cluster-a",
			})
			if err != nil {
				t.Fatalf("a recording was refused over its retention: %v", err)
			}
			if got := resp.RecordingRetentionDays; (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("recording_retention_days = %v, want %v", describeDays(got), describeDays(tc.want))
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

func describeDays(days *int32) any {
	if days == nil {
		return "unset"
	}
	return *days
}

// A plan cap that cannot be read is unknown, not thirty days: a clip or upload
// created then would be deleted although the account keeps its media.
func TestInitialRetentionIsUnknownWithoutThePlanCap(t *testing.T) {
	for name, configured := range map[string]bool{"billing unavailable": true, "billing not configured": false} {
		t.Run(name, func(t *testing.T) {
			s, _, done := newMockServer(t)
			defer done()
			if configured {
				s.purserClient = startPurserEntitlementFake(t, &purserEntitlementFake{
					billingStatus: func(context.Context, *purserpb.GetTenantBillingStatusRequest) (*purserpb.GetTenantBillingStatusResponse, error) {
						return nil, status.Error(codes.Unavailable, "billing temporarily unavailable")
					},
				})
			}
			days, err := s.resolveInitialRetention(t.Context(), commodorepb.MediaRetentionTarget_MEDIA_RETENTION_TARGET_VOD, "tenant", "")
			if err == nil {
				t.Fatalf("resolved %d days without knowing the plan cap", days)
			}
		})
	}
}

// An upload whose retention choice cannot be read is refused before anything
// is registered.
func TestUploadIsRefusedWhenItsRetentionChoiceCannotBeRead(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.purserClient = startPurserEntitlementFake(t, &purserEntitlementFake{})
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	s.foghornPool, s.routeCacheTTL = pool, time.Minute
	s.routeCache = map[string]*clusterRoute{"tenant": {
		clusterID: "cell", foghornAddr: "127.0.0.1:1", resolvedAt: time.Now(), admissionResolvedAt: time.Now(),
	}}
	expectUniqueArtifactIdentifiers(mock)
	mock.ExpectQuery("GetTenantMediaRetentionPolicy").WithArgs("tenant").WillReturnError(errors.New("policy read failed"))
	_, err := s.CreateVodUpload(ctxAs("user", "tenant", "owner"), &sharedpb.CreateVodUploadRequest{
		Filename: "talk.mp4", SizeBytes: 100, KeepOriginal: proto.Bool(true),
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("CreateVodUpload = %v, want Unavailable", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
