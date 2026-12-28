package grpc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"frameworks/api_control/internal/clusterurls"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/assetview"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	moderatedStreamID = "60000000-0000-4000-8000-0000000000c1"
	moderatedTenantID = "10000000-0000-4000-8000-0000000000c2"
)

var operatorStreamColumns = []string{
	"id", "tenant_id", "user_id", "title", "internal_name", "playback_id", "ingest_mode",
	"active_ingest_cluster_id", "last_ingest_cluster_id", "active_ingest_cluster_updated_at", "created_at",
	"tenant_suspended", "block_reason", "blocked_by", "blocked_at",
}

func operatorJWTContext() context.Context {
	return context.WithValue(ctxAsOperator("op-user", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
}

func expectOperatorStream(mock sqlmock.Sqlmock, blockedAt any) {
	mock.ExpectQuery("GetOperatorStreamIDByPlaybackID").WithArgs("pirate-playback").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(moderatedStreamID))
	mock.ExpectQuery("GetOperatorStreamByID").WithArgs(moderatedStreamID).
		WillReturnRows(sqlmock.NewRows(operatorStreamColumns).AddRow(
			moderatedStreamID, moderatedTenantID, "user-1", "match", "live+pirate", "pirate-playback", "push",
			"cluster-eu", "cluster-eu", time.Now(), time.Now(), false, "", "", blockedAt))
}

func expectClaimedPublisher(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("LockOperatorIngestStopTarget").WithArgs(moderatedTenantID, moderatedStreamID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "internal_name", "ingest_mode", "active_ingest_claim_id", "control_cell_id", "claim_recently_released"}).
			AddRow(moderatedStreamID, "live+pirate", "push", "claim-1", "cell-eu", false))
}

// Blocking a stream by playback ID records the block, republishes its media
// authority, and queues a stop that publishes that authority first.
func TestAdminBlockStreamBlocksRepublishesAndStops(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	expectOperatorStream(mock, nil)
	mock.ExpectExec("InsertStreamOperatorBlock").WithArgs(moderatedStreamID, moderatedTenantID, "pirated football", "op-user").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("enqueue_live_stream_media_authority_refresh").WithArgs(moderatedStreamID, moderatedTenantID, "operator_blocked").
		WillReturnResult(sqlmock.NewResult(0, 0))
	expectClaimedPublisher(mock)
	mock.ExpectExec("INSERT INTO commodore.media_authority_refresh_obligations").
		WithArgs(sqlmock.AnyArg(), moderatedTenantID, "requested", sqlmock.AnyArg(), refreshingStopPayload{}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(moderatedTenantID, "op-user", moderatedStreamID, "stream_blocked", "pirated football").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := s.AdminBlockStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "pirated football"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetBlocked() || !resp.GetChanged() || !resp.GetIngestStopRequested() || resp.GetStreamId() != moderatedStreamID {
		t.Fatalf("block = %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// refreshingStopPayload matches an ingest stop payload that republishes the
// stream's authority before the stop.
type refreshingStopPayload struct{}

func (refreshingStopPayload) Match(v driver.Value) bool {
	raw := fmt.Sprintf("%s", v)
	return strings.Contains(raw, `"refresh_authority":true`) && strings.Contains(raw, `"claim_id":"claim-1"`)
}

// Stopping disconnects the publisher without blocking the stream.
func TestAdminStopStreamQueuesStopWithoutBlocking(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	expectOperatorStream(mock, nil)
	expectClaimedPublisher(mock)
	mock.ExpectExec("INSERT INTO commodore.media_authority_refresh_obligations").
		WithArgs(sqlmock.AnyArg(), moderatedTenantID, "requested", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(moderatedTenantID, "op-user", moderatedStreamID, "stream_stopped", "takedown").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "takedown"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetBlocked() || !resp.GetIngestStopRequested() {
		t.Fatalf("stop = %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The GraphQL API and dashboard name a stream by its Relay ID, so an operator
// command given that ID moderates the stream it encodes.
func TestAdminStopStreamAcceptsRelayStreamID(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectQuery("GetOperatorStreamByID").WithArgs(moderatedStreamID).
		WillReturnRows(sqlmock.NewRows(operatorStreamColumns).AddRow(
			moderatedStreamID, moderatedTenantID, "user-1", "match", "live+pirate", "pirate-playback", "push",
			"cluster-eu", "cluster-eu", time.Now(), time.Now(), false, "", "", nil))
	expectClaimedPublisher(mock)
	mock.ExpectExec("INSERT INTO commodore.media_authority_refresh_obligations").
		WithArgs(sqlmock.AnyArg(), moderatedTenantID, "requested", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(moderatedTenantID, "op-user", moderatedStreamID, "stream_stopped", "takedown").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{
		Stream: globalid.Encode(globalid.TypeStream, moderatedStreamID), Reason: "takedown",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetStreamId() != moderatedStreamID || !resp.GetIngestStopRequested() {
		t.Fatalf("stop = %+v", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A Relay ID of another node type is not a stream reference.
func TestAdminInspectStreamRefusesRelayIDOfAnotherType(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	_, err := s.AdminInspectStream(operatorJWTContext(), &commodorepb.AdminInspectStreamRequest{
		Stream: globalid.Encode(globalid.TypeClip, moderatedStreamID),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("inspect clip id: err = %v, want InvalidArgument", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminUnblockStreamRepublishesAuthority(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	expectOperatorStream(mock, time.Now())
	mock.ExpectExec("DeleteStreamOperatorBlock").WithArgs(moderatedStreamID, moderatedTenantID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("enqueue_live_stream_media_authority_refresh").WithArgs(moderatedStreamID, moderatedTenantID, "operator_unblocked").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(moderatedTenantID, "op-user", moderatedStreamID, "stream_unblocked", "appeal upheld").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	resp, err := s.AdminUnblockStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "appeal upheld"})
	if err != nil || resp.GetBlocked() || !resp.GetChanged() {
		t.Fatalf("unblock = %+v, %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStreamModerationRequiresOperatorAndReason(t *testing.T) {
	s, _, done := newMockServer(t)
	defer done()
	tenantOwner := context.WithValue(ctxAs("u1", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	if _, err := s.AdminBlockStream(tenantOwner, &commodorepb.AdminStreamModerationRequest{Stream: moderatedStreamID, Reason: "x"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant owner block = %v, want PermissionDenied", err)
	}
	if _, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: moderatedStreamID}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("stop without reason = %v, want InvalidArgument", err)
	}
}

// A blocked stream's key is refused at publish admission.
func TestValidateStreamKeyRefusesOperatorBlockedStream(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("FROM commodore.streams").WithArgs("blocked-key").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "tenant_id", "internal_name", "is_active", "is_recording_enabled", "playback_id", "ingest_mode", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "last_ingest_cluster_id", "operator_blocked"}).
			AddRow(moderatedStreamID, "user-1", moderatedTenantID, "pirate", true, false, "pirate-playback", "push", nil, nil, "", true))
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := s.ValidateStreamKey(ctx, &commodorepb.ValidateStreamKeyRequest{StreamKey: "blocked-key"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetValid() || resp.GetRejectionReason() != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED {
		t.Fatalf("blocked key = %+v, want STREAM_BLOCKED", resp)
	}
}

// A block committed before its stream's media authority republishes still
// refuses the lease: the cell presents the pre-block pair, which matches the
// published one until the authority refresh runs.
func TestAcquirePublisherLeaseRefusesOperatorBlockedStream(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("publisher_lease_abandonments").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery("IsTenantSuspended").WithArgs(moderatedTenantID).WillReturnRows(sqlmock.NewRows([]string{"suspended"}).AddRow(false))
	mock.ExpectQuery("LockLiveStreamRecordingConfiguration").WithArgs(moderatedTenantID, moderatedStreamID).WillReturnRows(sqlmock.NewRows([]string{
		"is_recording_enabled", "dvr_chapter_mode", "dvr_chapter_interval_seconds", "active_ingest_cluster_id", "active_ingest_claim_id",
		"active_ingest_node_id", "active_ingest_control_cell_id", "active_ingest_cluster_updated_at",
	}).AddRow(false, nil, nil, nil, nil, nil, nil, nil))
	mock.ExpectQuery("stream_operator_blocks").WithArgs(moderatedTenantID, moderatedStreamID).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(true))
	mock.ExpectCommit()
	digest := make([]byte, 32)
	resp, err := s.AcquirePublisherLease(serviceCtx(), &commodorepb.PublisherLeaseRequest{
		TenantId: moderatedTenantID, StreamId: moderatedStreamID, InternalName: "pirate", ClusterId: "cluster-eu", ControlCellId: "cell-eu",
		NodeId: "node-eu", ExecutionToken: "exec-1", TenantAuthorityVersion: 2, ObjectAuthorityVersion: 2, TenantPayloadSha256: digest, ObjectPayloadSha256: digest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetOutcome() != commodorepb.PublisherLeaseOutcome_PUBLISHER_LEASE_OUTCOME_DENIED ||
		resp.GetRejectionReason() != commodorepb.StreamKeyRejectionReason_STREAM_KEY_REJECTION_STREAM_BLOCKED {
		t.Fatalf("lease for a blocked stream = %+v, want DENIED", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A blocked stream's playback policy is refused to its owner and to the
// service path, and stays hidden from other tenants.
func TestResolvePlaybackPolicyRefusesOperatorBlockedStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want codes.Code
	}{
		{"service", context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service"), codes.PermissionDenied},
		{"owner", ctxAs("user-1", moderatedTenantID, "member"), codes.PermissionDenied},
		{"other_tenant", ctxAs("user-2", testTenantID, "member"), codes.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, done := newMockServer(t)
			defer done()
			mock.ExpectQuery("FROM commodore.streams").WithArgs("pirate-playback").
				WillReturnRows(sqlmock.NewRows([]string{"playback_policy", "playback_webhook_secret_enc", "tenant_id", "operator_blocked"}).
					AddRow("", nil, moderatedTenantID, true))
			_, err := s.ResolvePlaybackPolicy(tc.ctx, &commodorepb.ResolvePlaybackPolicyRequest{PlaybackId: "pirate-playback"})
			if status.Code(err) != tc.want {
				t.Fatalf("resolve = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestListWithheldAssetKeysIsServiceOnly(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	if _, err := s.ListWithheldAssetKeys(operatorJWTContext(), &commodorepb.ListWithheldAssetKeysRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("operator JWT = %v, want PermissionDenied", err)
	}
	mock.ExpectQuery("ListWithheldAssetKeys").WillReturnRows(sqlmock.NewRows([]string{"asset_key"}).AddRow(moderatedStreamID).AddRow("clip-hash"))
	resp, err := s.ListWithheldAssetKeys(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service"), &commodorepb.ListWithheldAssetKeysRequest{})
	if err != nil || len(resp.GetAssetKeys()) != 2 {
		t.Fatalf("withheld = %+v, %v", resp, err)
	}
}

// Inspect signs the thumbnail links with a grant Chandler verifies under the
// same service token.
func TestAdminInspectStreamSignsOperatorThumbnailLinks(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	s.assetViewToken = "service-token"
	s.clusterURLs = clusterurls.NewResolver(nil, logging.NewLogger(), "https://chandler.eu.example")
	expectOperatorStream(mock, time.Now())
	resp, err := s.AdminInspectStream(operatorJWTContext(), &commodorepb.AdminInspectStreamRequest{Stream: "pirate-playback"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetBlocked() || resp.GetPlaybackId() != "pirate-playback" {
		t.Fatalf("inspect = %+v", resp)
	}
	poster, err := url.Parse(resp.GetPosterUrl())
	if err != nil || !strings.HasPrefix(resp.GetPosterUrl(), "https://chandler.eu.example/assets/"+moderatedStreamID+"/poster.jpg?") {
		t.Fatalf("poster url = %q", resp.GetPosterUrl())
	}
	if !assetview.Verify([]string{"service-token"}, moderatedStreamID, poster.Query().Get(assetview.QueryParam), time.Now()) {
		t.Fatalf("poster grant does not verify: %q", resp.GetPosterUrl())
	}
}

// The compiler publishes a blocked stream as inactive instead of compiling its
// tenant's live authority.
func TestCompileLiveStreamAuthorityDeniesOperatorBlockedStream(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectQuery("GetLiveStreamMediaAuthoritySource").WithArgs(moderatedStreamID).WillReturnRows(sqlmock.NewRows([]string{
		"stream_id", "tenant_id", "user_id", "internal_name", "playback_id", "stream_key", "ingest_mode", "requires_auth", "is_recording_enabled", "dvr_chapter_mode", "dvr_chapter_interval_seconds",
		"playback_policy", "playback_webhook_secret_enc", "active_ingest_cluster_id", "last_ingest_cluster_id", "deleted_at", "age_seconds", "ingest_lease_age_seconds", "may_publish", "operator_blocked",
	}).AddRow(moderatedStreamID, moderatedTenantID, "user-1", "pirate", "pirate-playback", "stream-key", "push", false, false, nil, nil, "", "", "cluster-eu", "cluster-eu", nil, 60, 1, true, true))
	mock.ExpectQuery("IsTenantSuspended").WithArgs(moderatedTenantID).WillReturnRows(sqlmock.NewRows([]string{"suspended"}).AddRow(false))
	mock.ExpectQuery("GetCurrentMediaAuthorityPayload").WithArgs("media_object", sqlmock.AnyArg()).WillReturnError(sql.ErrNoRows)
	if err := s.compileLiveStreamAuthority(context.Background(), moderatedStreamID); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
