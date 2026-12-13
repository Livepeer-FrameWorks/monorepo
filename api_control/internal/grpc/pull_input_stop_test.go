package grpc

import (
	"context"
	"database/sql/driver"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/DATA-DOG/go-sqlmock"
	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	controlpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
)

func expectOperatorPullStream(mock sqlmock.Sqlmock, blockedAt any) {
	mock.ExpectQuery("GetOperatorStreamByID").WithArgs(moderatedStreamID).
		WillReturnRows(sqlmock.NewRows(operatorStreamColumns).AddRow(
			moderatedStreamID, moderatedTenantID, "user-1", "match", "pirate", "pirate-playback", "pull",
			"cluster-eu", "cluster-eu", time.Now(), time.Now(), false, "", "", blockedAt))
}

// pullStopPayload matches an ingest stop for a pull input that publishes the
// stream's denied authority before the stop.
type pullStopPayload struct{}

func (pullStopPayload) Match(v driver.Value) bool {
	raw := fmt.Sprintf("%s", v)
	return strings.Contains(raw, `"pull":true`) && strings.Contains(raw, `"refresh_authority":true`) &&
		strings.Contains(raw, `"internal_name":"pirate"`) && strings.Contains(raw, `"stream_id":"`+moderatedStreamID+`"`)
}

// Blocking a pull stream queues a stop for its running input, the same
// durable stop a push publisher gets.
func TestAdminBlockStreamQueuesPullInputStop(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectQuery("GetOperatorStreamIDByPlaybackID").WithArgs("pirate-playback").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(moderatedStreamID))
	expectOperatorPullStream(mock, nil)
	mock.ExpectExec("InsertStreamOperatorBlock").WithArgs(moderatedStreamID, moderatedTenantID, "pirated football", "op-user").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("enqueue_live_stream_media_authority_refresh").WithArgs(moderatedStreamID, moderatedTenantID, "operator_blocked").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO commodore.media_authority_refresh_obligations").
		WithArgs(sqlmock.AnyArg(), moderatedTenantID, "requested", sqlmock.AnyArg(), pullStopPayload{}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("RecordOperatorAccountAudit").WithArgs(moderatedTenantID, "op-user", moderatedStreamID, "stream_blocked", "pirated football").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	resp, err := s.AdminBlockStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "pirated football"})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetBlocked() || !resp.GetIngestStopRequested() {
		t.Fatalf("block = %+v, want blocked with the input stop queued", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Stopping without blocking leaves a pull input running: Mist would start it
// again for the next viewer, so only a block stops it.
func TestAdminStopStreamLeavesPullInput(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	mock.ExpectBegin()
	mock.ExpectQuery("GetOperatorStreamIDByPlaybackID").WithArgs("pirate-playback").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(moderatedStreamID))
	expectOperatorPullStream(mock, nil)
	mock.ExpectCommit()
	resp, err := s.AdminStopStream(operatorJWTContext(), &commodorepb.AdminStreamModerationRequest{Stream: "pirate-playback", Reason: "takedown"})
	if err != nil || resp.GetIngestStopRequested() {
		t.Fatalf("stop = %+v, %v; want no queued stop", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type pullStopFoghorn struct {
	foghornpb.UnimplementedTenantControlServiceServer
	mu    sync.Mutex
	stops []*controlpb.TerminateStreamSessionsRequest
}

func (f *pullStopFoghorn) TerminateStreamSessions(_ context.Context, req *controlpb.TerminateStreamSessionsRequest) (*controlpb.TerminateTenantStreamsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, req)
	return &controlpb.TerminateTenantStreamsResponse{StreamsTerminated: 1, SessionsTerminated: 1, StreamNames: req.GetStreamNames()}, nil
}

func (f *pullStopFoghorn) received() []*controlpb.TerminateStreamSessionsRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*controlpb.TerminateStreamSessionsRequest(nil), f.stops...)
}

func startPullStopFoghorn(t *testing.T, s *CommodoreServer, cells ...string) *pullStopFoghorn {
	t.Helper()
	fake := &pullStopFoghorn{}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	foghornpb.RegisterTenantControlServiceServer(rpc, fake)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(rpc.Stop)
	s.foghornPool = foghornclient.NewPool(foghornclient.PoolConfig{Logger: logrus.New(), AllowInsecure: true})
	t.Cleanup(func() { _ = s.foghornPool.Close() })
	for _, cell := range cells {
		s.foghornDiscovery.Store(cell, &foghornDiscoveryEntry{addrs: []string{listener.Addr().String()}, at: time.Now()})
	}
	return fake
}

func pullStopObligation() commodoredb.ClaimMediaAuthorityObligationsRow {
	return commodoredb.ClaimMediaAuthorityObligationsRow{
		Lane: commodoredb.MediaAuthorityLaneIngestStop, TargetKey: "ingest_stop:pull-1", TenantID: moderatedTenantID,
		TargetKind: commodoredb.MediaAuthorityTargetLiveStream, LastReason: "requested",
	}
}

func expectPullStopPayload(mock sqlmock.Sqlmock, refreshAuthority bool) {
	payload := fmt.Sprintf(`{"stream_id":%q,"internal_name":"pirate","refresh_authority":%t,"pull":true}`, moderatedStreamID, refreshAuthority)
	mock.ExpectQuery("GetIngestStopObligationPayload").WithArgs(moderatedTenantID, "ingest_stop:pull-1").
		WillReturnRows(sqlmock.NewRows([]string{"ingest_stop_payload"}).AddRow([]byte(payload)))
}

// The queued stop ends the blocked pull input on every cell that holds the
// stream, by its internal name.
func TestPullInputStopEndsTheInputOnEveryCell(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	foghorn := startPullStopFoghorn(t, s, "cell-a", "cell-b")
	expectPullStopPayload(mock, false)
	expectOperatorPullStream(mock, time.Now())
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
		if stop.GetTenantId() != moderatedTenantID || len(stop.GetStreamNames()) != 1 || stop.GetStreamNames()[0] != "pirate" || stop.GetReason() != operatorBlockedRevision {
			t.Fatalf("stop = %+v, want the blocked stream by internal name", stop)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A block lifted before the stop ran leaves the input alone.
func TestPullInputStopSkipsAnUnblockedStream(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	foghorn := startPullStopFoghorn(t, s, "cell-a")
	expectPullStopPayload(mock, false)
	expectOperatorPullStream(mock, nil)
	if err := s.applyIngestStopObligation(t.Context(), pullStopObligation()); err != nil {
		t.Fatal(err)
	}
	if stops := foghorn.received(); len(stops) != 0 {
		t.Fatalf("an unblocked pull input was stopped: %+v", stops)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The stop never runs before the denied authority is published: Mist would
// start the input again for the next viewer under the cell's old authority.
func TestPullInputStopWaitsForTheDeniedAuthority(t *testing.T) {
	s, mock, done := newMockServer(t)
	defer done()
	foghorn := startPullStopFoghorn(t, s, "cell-a")
	expectPullStopPayload(mock, true)
	expectOperatorPullStream(mock, time.Now())
	if err := s.applyIngestStopObligation(t.Context(), pullStopObligation()); err == nil {
		t.Fatal("the stop completed without publishing the denied authority")
	}
	if stops := foghorn.received(); len(stops) != 0 {
		t.Fatalf("the input was stopped before its authority was denied: %+v", stops)
	}
}
