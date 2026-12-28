package grpc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	controlpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
)

func expectReleasedPublisherClaim(mock sqlmock.Sqlmock, recently bool) {
	mock.ExpectQuery("LockOperatorIngestStopTarget").WithArgs(moderatedTenantID, moderatedStreamID).
		WillReturnRows(sqlmock.NewRows([]string{"id", "internal_name", "ingest_mode", "active_ingest_claim_id", "control_cell_id", "claim_recently_released"}).
			AddRow(moderatedStreamID, "pirate", "push", nil, "", recently))
}

type endedStopPayload struct{}

func (endedStopPayload) Match(v driver.Value) bool {
	raw := fmt.Sprintf("%s", v)
	return strings.Contains(raw, `"ended":true`) && strings.Contains(raw, `"claim_id":""`)
}

// The claim is released as soon as the session ends, while the publisher may
// still be connected. The stop is queued for it all the same.
func TestAdminStopStreamQueuesStopAfterTheClaimWasReleased(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	expectOperatorStream(mock, nil)
	expectReleasedPublisherClaim(mock, true)
	mock.ExpectExec("INSERT INTO commodore.media_authority_refresh_obligations").
		WithArgs(sqlmock.AnyArg(), moderatedTenantID, "requested", sqlmock.AnyArg(), endedStopPayload{}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	response, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "takedown"})
	if err != nil || !response.GetIngestStopRequested() {
		t.Fatalf("stop = %+v, %v", response, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminStopStreamReportsNothingToStopForAnIdleStream(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	expectOperatorStream(mock, nil)
	expectReleasedPublisherClaim(mock, false)
	mock.ExpectCommit()
	response, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "takedown"})
	if err != nil || response.GetIngestStopRequested() {
		t.Fatalf("stop = %+v, %v", response, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func (f *pullStopFoghorn) TerminateClaimedStreamSessions(_ context.Context, req *controlpb.TerminateStreamSessionsRequest) (*controlpb.TerminateTenantStreamsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, req)
	return &controlpb.TerminateTenantStreamsResponse{}, nil
}

// The queued stop goes to every cell that held the stream and never names an
// open session.
func TestEndedPublisherStopReachesEveryCell(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	foghorn := startPullStopFoghorn(t, s, "cell-a", "cell-b")
	mock.ExpectQuery("GetIngestStopObligationPayload").WithArgs(moderatedTenantID, "ingest_stop:pull-1").
		WillReturnRows(sqlmock.NewRows([]string{"ingest_stop_payload"}).AddRow([]byte(`{"stream_id":"` + moderatedStreamID + `","internal_name":"pirate","claim_id":"","ended":true}`)))
	mock.ExpectQuery("ListAccountIngestCells").WithArgs(moderatedTenantID, moderatedStreamID).
		WillReturnRows(sqlmock.NewRows([]string{"cell_id"}).AddRow("cell-a").AddRow("cell-b"))
	if err := s.applyIngestStopObligation(t.Context(), pullStopObligation()); err != nil {
		t.Fatal(err)
	}
	stops := foghorn.received()
	if len(stops) != 2 {
		t.Fatalf("stops = %d, want one per cell", len(stops))
	}
	for _, stop := range stops {
		if !stop.GetEndedPublishersOnly() || len(stop.GetClaimFences()) != 0 || stop.GetStreamNames()[0] != "pirate" {
			t.Fatalf("stop = %+v", stop)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
