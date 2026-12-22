package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/appconfig"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

func configureLivepeerAuthNode(t *testing.T, healthy, ingest, processing bool) *state.StreamStateManager {
	t.Helper()
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "test-job-secret"})
	oldLogger := logger
	if logger == nil {
		logger = logging.NewLogger()
	}
	t.Cleanup(func() { logger = oldLogger })
	oldCluster := clusterID
	clusterID = "media-gateway"
	t.Cleanup(func() { clusterID = oldCluster })
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	sm.SetNodeInfo("edge-1", "http://203.0.113.4:4242", true, nil, nil, "", "", nil)
	sm.TouchNode("edge-1", healthy)
	sm.SetNodeConnectionInfo(context.Background(), "edge-1", "203.0.113.4", "tenant-1", "edge-cell", nil)
	sm.UpdateNodeMetrics("edge-1", struct {
		CPU                  float64
		RAMMax               float64
		RAMCurrent           float64
		UpSpeed              float64
		DownSpeed            float64
		BWLimit              float64
		CapIngest            bool
		CapEdge              bool
		CapStorage           bool
		CapProcessing        bool
		Roles                []string
		StorageCapacityBytes uint64
		StorageUsedBytes     uint64
		ProcessingClasses    map[string]state.ClassCapacity
	}{CapEdge: true, CapIngest: ingest, CapProcessing: processing, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 1, Ready: []string{"slot-1"}},
	}})
	return sm
}

func mintLivepeerAuthToken(t *testing.T, claims control.TranscodeJobClaims) string {
	t.Helper()
	claims.NodeID = "edge-1"
	claims.ClusterID = "edge-cell"
	claims.TenantID = "tenant-1"
	claims.AllowedGatewayClusterIDs = []string{"media-gateway"}
	claims.IssuedAt = time.Now().Unix()
	token, err := control.MintTranscodeJobToken("test-job-secret", claims)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// captureHandlerLogs sends the package logger's output to the returned buffer.
func captureHandlerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	oldLogger := logger
	t.Cleanup(func() { logger = oldLogger })
	logs := &bytes.Buffer{}
	logger = logging.NewLogger()
	logger.SetOutput(logs)
	return logs
}

func TestHandleLivepeerAuthRejectsInvalidTokenWithHTTP403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := captureHandlerLogs(t)
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	oldDB := db
	db = mockDB
	t.Cleanup(func() { db = oldDB; _ = mockDB.Close() })

	body := []byte(`{"url":"http://gateway/live/processing+secret-artifact/0.ts","remoteIP":"203.0.113.4","jobToken":"presented-job-token"}`)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/livepeer/auth", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.RemoteAddr = "198.51.100.7:4000"
	HandleLivepeerAuth(c)
	if !strings.Contains(logs.String(), "198.51.100.7") || !strings.Contains(logs.String(), authRejectInvalidToken) || strings.Contains(logs.String(), "presented-job-token") {
		t.Fatalf("the refusal log needs the caller's address and the reason, and no token: %s", logs)
	}
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing token status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("missing token reached database: %v", err)
	}
}

func TestAuthorizeSignedLivepeerJobRejectsManifestIPClusterAndCapabilityDrift(t *testing.T) {
	configureLivepeerAuthNode(t, true, false, false)
	claims := control.TranscodeJobClaims{
		ManifestID: "processing+artifact", JobID: "job-1", AttemptOrGeneration: "2", Session: "job-1", SpecDigest: strings.Repeat("a", 64),
	}
	token := mintLivepeerAuthToken(t, claims)

	for _, tc := range []struct {
		name, manifestID, remoteIP, wantReason string
	}{
		{name: "manifest swap", manifestID: "processing+other", remoteIP: "203.0.113.4", wantReason: authRejectInvalidToken + "_" + tokenCheckManifestMismatch},
		{name: "unrecognized remote IP", manifestID: "processing+artifact", remoteIP: "203.0.113.9", wantReason: authRejectNodeMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := authorizeSignedLivepeerJob(context.Background(), tc.manifestID, livepeerAuthRequest{JobToken: token, RemoteIP: tc.remoteIP})
			if got != nil || reason != tc.wantReason {
				t.Fatalf("reason=%q context=%+v, want %q", reason, got, tc.wantReason)
			}
		})
	}

	oldCluster := clusterID
	clusterID = "unapproved-gateway"
	got, reason := authorizeSignedLivepeerJob(context.Background(), "processing+artifact", livepeerAuthRequest{JobToken: token, RemoteIP: "203.0.113.4"})
	clusterID = oldCluster
	if got != nil || reason != authRejectInvalidToken+"_"+tokenCheckGatewayCluster {
		t.Fatalf("unapproved gateway cluster: reason=%q context=%+v", reason, got)
	}

	got, reason = authorizeSignedLivepeerJob(context.Background(), "processing+artifact", livepeerAuthRequest{JobToken: token, RemoteIP: "203.0.113.4"})
	if got != nil || reason != authRejectNodeCapability {
		t.Fatalf("missing processing capability: reason=%q context=%+v", reason, got)
	}
}

func TestAuthorizeSignedLivepeerLiveJobBindsGenerationAndCanonicalSpec(t *testing.T) {
	sm := configureLivepeerAuthNode(t, true, true, false)
	normalizedCounter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_livepeer_auth_profile_normalized_total"}, nil)
	oldMetrics := metrics
	metrics = &FoghornMetrics{LivepeerAuthProfileNormalized: normalizedCounter}
	t.Cleanup(func() { metrics = oldMetrics })
	processesJSON := `[{"process":"Livepeer","target_profiles":[{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"}],"workload":"live","deadline_ms":1000,"min_speed":1,"frameworks_gateway_cluster_ids":["media-gateway"]}]`
	digest, err := mist.LivepeerJobSpecDigest(processesJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.UpdateStreamFromBuffer("live+stream", "stream", "edge-1", "tenant-1", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	sm.SetStreamStreamID("stream", "stream-id")
	if _, err := sm.BindStreamLivepeerAuth("stream", processesJSON, digest, "state:generation-1"); err != nil {
		t.Fatal(err)
	}
	claims := control.TranscodeJobClaims{
		ManifestID: "live+stream", AttemptOrGeneration: "state:generation-1", Session: "state:generation-1", SpecDigest: digest,
	}
	token := mintLivepeerAuthToken(t, claims)
	request := livepeerAuthRequest{
		JobToken: token, RemoteIP: "203.0.113.4", Source: livepeerSource{Width: 1280, Height: 720, FPS: 30, Codec: "h264"},
		Profiles: []livepeerJSONProfile{{"name": "360p", "bitrate": 900000, "height": 360, "profile": "H264ConstrainedHigh"}},
	}
	got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream", request)
	if got == nil || reason != "" || got.StreamID != "stream-id" || got.Workload != "live" || got.SpecDigest != digest {
		t.Fatalf("live authorization failed: reason=%q context=%+v", reason, got)
	}
	if got := testutil.ToFloat64(normalizedCounter.WithLabelValues()); got != 1 {
		t.Fatalf("profile normalization counter=%v, want 1", got)
	}

	claims.AttemptOrGeneration = "state:generation-2"
	claims.Session = "state:generation-2"
	request.JobToken = mintLivepeerAuthToken(t, claims)
	got, reason = authorizeSignedLivepeerJob(context.Background(), "live+stream", request)
	if got != nil || reason != authRejectStaleJob {
		t.Fatalf("stale live generation accepted: reason=%q context=%+v", reason, got)
	}

	claims.AttemptOrGeneration = "state:generation-1"
	claims.Session = "state:generation-1"
	claims.SpecDigest = strings.Repeat("b", 64)
	request.JobToken = mintLivepeerAuthToken(t, claims)
	got, reason = authorizeSignedLivepeerJob(context.Background(), "live+stream", request)
	if got != nil || reason != authRejectStaleJob {
		t.Fatalf("tampered live spec digest accepted: reason=%q context=%+v", reason, got)
	}
}

const liveAuthProcessesJSON = `[{"process":"Livepeer","target_profiles":[{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"}],"workload":"live","deadline_ms":1000,"min_speed":1,"frameworks_gateway_cluster_ids":["media-gateway"]}]`

var liveAuthSessionColumns = []string{"session_id", "tenant_id", "node_id", "ingest_cluster_id", "stream_internal_name", "processes_json", "stream_id", "projection_state", "ended", "ended_reason"}

// expectLiveAuthSession installs a mock database answering the live-session lookup for sessionID
// with one row in the given state, bound to the token's node, cluster and tenant.
func expectLiveAuthSession(t *testing.T, sessionID, projectionState string, ended bool, endedReason string) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	oldDB := db
	db = mockDB
	t.Cleanup(func() { db = oldDB; _ = mockDB.Close() })
	mock.ExpectQuery(`FROM foghorn\.ingest_sessions s`).
		WithArgs(sessionID, "stream").
		WillReturnRows(sqlmock.NewRows(liveAuthSessionColumns).AddRow(
			sessionID, "tenant-1", "edge-1", "edge-cell", "stream", liveAuthProcessesJSON,
			"stream-id", projectionState, ended, endedReason))
	return mock
}

func liveAuthRequest(t *testing.T, session string) livepeerAuthRequest {
	t.Helper()
	digest, err := mist.LivepeerJobSpecDigest(liveAuthProcessesJSON)
	if err != nil {
		t.Fatal(err)
	}
	return livepeerAuthRequest{
		JobToken: mintLivepeerAuthToken(t, control.TranscodeJobClaims{
			ManifestID: "live+stream", AttemptOrGeneration: session, Session: session, SpecDigest: digest,
		}),
		RemoteIP: "203.0.113.4", Source: livepeerSource{Width: 1280, Height: 720, FPS: 30, Codec: "h264"},
	}
}

// A buffer that outlives its publisher keeps the process config Foghorn signed
// for the previous ingest session. After a republish that session has ended, so
// a restarted Livepeer process presenting its token is refused as session_ended,
// and the log names the ended session and why it ended.
func TestAuthorizeSignedLivepeerLiveJobLogsEndedSessionOnRepublish(t *testing.T) {
	configureLivepeerAuthNode(t, true, true, false)
	logs := logrustest.NewLocal(logger)
	const endedSession = "11111111-1111-4111-8111-111111111111"
	mock := expectLiveAuthSession(t, endedSession, "active", true, "closed")

	got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", liveAuthRequest(t, endedSession))
	if got != nil || reason != authRejectSessionEnded {
		t.Fatalf("ended-session live token: reason=%q context=%+v, want session_ended", reason, got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	entry := logs.LastEntry()
	if entry == nil || entry.Data["token_session"] != endedSession || entry.Data["ended_reason"] != "closed" ||
		entry.Data["stream"] != "live+stream" {
		t.Fatalf("rejection log does not name the ended session: %+v", entry)
	}
}

// A node whose control stream dropped is marked unhealthy and stale at once, while Mist keeps
// ingesting and transcoding. A Livepeer process that (re)authorises during that outage presents a
// token for a session that is still open and projected on that node: the job stands.
func TestAuthorizeSignedLivepeerLiveJobStandsThroughControlLoss(t *testing.T) {
	sm := configureLivepeerAuthNode(t, true, true, false)
	sm.MarkNodeDisconnected("edge-1")
	if node := sm.GetNodeState("edge-1"); node == nil || node.IsHealthy || !node.IsStale {
		t.Fatalf("control loss did not mark the node unhealthy and stale: %+v", node)
	}
	const openSession = "22222222-2222-4222-8222-222222222222"
	mock := expectLiveAuthSession(t, openSession, "active", false, "")

	got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", liveAuthRequest(t, openSession))
	if got == nil || reason != "" {
		t.Fatalf("open session refused during control loss: reason=%q", reason)
	}
	if got.StreamID != "stream-id" || got.TenantID != "tenant-1" || got.NodeID != "edge-1" {
		t.Fatalf("authorised context = %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// After node_lost the session has ended and the node has been evicted from state, so its segment
// source no longer maps to a node. The refusal is the ended session, not a node mismatch.
func TestAuthorizeSignedLivepeerLiveJobRefusesNodeLostSessionAsEnded(t *testing.T) {
	configureLivepeerAuthNode(t, true, true, false)
	state.ResetDefaultManagerForTests()
	const lostSession = "33333333-3333-4333-8333-333333333333"
	mock := expectLiveAuthSession(t, lostSession, "active", true, "node_lost")

	got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", liveAuthRequest(t, lostSession))
	if got != nil || reason != authRejectSessionEnded {
		t.Fatalf("node_lost session: reason=%q context=%+v, want session_ended", reason, got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A session kept open past the node's 5-minute eviction (evidence of life) still authorises its
// transcode: with the node gone from state, the segment source binds on the node's Quartermaster
// inventory record — its recorded addresses, cluster and edge type.
func TestAuthorizeSignedLivepeerLiveJobBindsEvictedNodeOnInventoryRecord(t *testing.T) {
	const openSession = "55555555-5555-4555-8555-555555555555"
	record := func() *quartermasterpb.InfrastructureNode {
		external := "198.51.100.7"
		internal := "203.0.113.4"
		return &quartermasterpb.InfrastructureNode{NodeId: "edge-1", ClusterId: "edge-cell", NodeType: "edge", ExternalIp: &external, InternalIp: &internal}
	}
	cases := []struct {
		name       string
		remoteIP   string
		record     func() *quartermasterpb.InfrastructureNode
		lookupErr  error
		wantReason string
	}{
		{name: "recorded internal address", remoteIP: "203.0.113.4", record: record},
		{name: "recorded external address", remoteIP: "198.51.100.7", record: record},
		{name: "unrecorded address", remoteIP: "203.0.113.9", record: record, wantReason: authRejectNodeMismatch},
		{name: "other cluster", remoteIP: "203.0.113.4", record: func() *quartermasterpb.InfrastructureNode {
			r := record()
			r.ClusterId = "other-cell"
			return r
		}, wantReason: authRejectNodeBinding},
		{name: "not an edge", remoteIP: "203.0.113.4", record: func() *quartermasterpb.InfrastructureNode {
			r := record()
			r.NodeType = "core"
			return r
		}, wantReason: authRejectNodeBinding},
		{name: "record unreadable", remoteIP: "203.0.113.4", lookupErr: errors.New("quartermaster unavailable"), wantReason: authRejectNodeBinding},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configureLivepeerAuthNode(t, true, true, false)
			state.ResetDefaultManagerForTests()
			oldLookup := livepeerSourceNodeRecord
			t.Cleanup(func() { livepeerSourceNodeRecord = oldLookup })
			livepeerSourceNodeRecord = func(_ context.Context, nodeID string) (*quartermasterpb.InfrastructureNode, error) {
				if nodeID != "edge-1" {
					t.Fatalf("looked up node %q, want the token's node", nodeID)
				}
				if tc.lookupErr != nil {
					return nil, tc.lookupErr
				}
				return tc.record(), nil
			}
			expectLiveAuthSession(t, openSession, "active", false, "")
			request := liveAuthRequest(t, openSession)
			request.RemoteIP = tc.remoteIP
			got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", request)
			if reason != tc.wantReason {
				t.Fatalf("reason=%q context=%+v, want %q", reason, got, tc.wantReason)
			}
			if tc.wantReason == "" && (got == nil || got.NodeID != "edge-1" || got.StreamID != "stream-id") {
				t.Fatalf("authorised context = %+v", got)
			}
		})
	}
}

// A processing job needs the node's current capability report, so an evicted processing node is
// not bound on its inventory record.
func TestAuthorizeSignedLivepeerProcessingJobDoesNotBindEvictedNode(t *testing.T) {
	configureLivepeerAuthNode(t, true, true, true)
	state.ResetDefaultManagerForTests()
	oldLookup := livepeerSourceNodeRecord
	t.Cleanup(func() { livepeerSourceNodeRecord = oldLookup })
	livepeerSourceNodeRecord = func(context.Context, string) (*quartermasterpb.InfrastructureNode, error) {
		t.Fatal("a processing job must not bind on the inventory record")
		return nil, nil
	}
	request := livepeerAuthRequest{
		JobToken: mintLivepeerAuthToken(t, control.TranscodeJobClaims{
			ManifestID: "processing+artifact", AttemptOrGeneration: "0", Session: "job-1", JobID: "job-1", SpecDigest: strings.Repeat("a", 64),
		}),
		RemoteIP: "203.0.113.4",
	}
	if got, reason := authorizeSignedLivepeerJob(context.Background(), "processing+artifact", request); got != nil || reason != authRejectNodeMismatch {
		t.Fatalf("evicted processing node: reason=%q context=%+v, want node_mismatch", reason, got)
	}
}

// An open session does not stand in for the node binding: segments from an address that is not
// the token's node are still refused.
func TestAuthorizeSignedLivepeerLiveJobStillBindsSourceNode(t *testing.T) {
	configureLivepeerAuthNode(t, true, true, false)
	const openSession = "44444444-4444-4444-8444-444444444444"
	expectLiveAuthSession(t, openSession, "active", false, "")
	request := liveAuthRequest(t, openSession)
	request.RemoteIP = "203.0.113.9"
	got, reason := authorizeSignedLivepeerJob(context.Background(), "live+stream-Ab12Cd34", request)
	if got != nil || reason != authRejectNodeMismatch {
		t.Fatalf("foreign source address: reason=%q context=%+v, want node_mismatch", reason, got)
	}
}

func TestAuthorizeSignedLivepeerProcessingJobReturnsStoredCanonicalContract(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "test-job-secret"})
	oldCluster := clusterID
	clusterID = "media-gateway"
	t.Cleanup(func() { clusterID = oldCluster })

	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	sm.SetNodeInfo("edge-1", "http://203.0.113.4:4242", true, nil, nil, "", "", nil)
	sm.TouchNode("edge-1", true)
	sm.SetNodeConnectionInfo(context.Background(), "edge-1", "203.0.113.4", "tenant-1", "edge-cell", nil)
	sm.UpdateNodeMetrics("edge-1", struct {
		CPU                  float64
		RAMMax               float64
		RAMCurrent           float64
		UpSpeed              float64
		DownSpeed            float64
		BWLimit              float64
		CapIngest            bool
		CapEdge              bool
		CapStorage           bool
		CapProcessing        bool
		Roles                []string
		StorageCapacityBytes uint64
		StorageUsedBytes     uint64
		ProcessingClasses    map[string]state.ClassCapacity
	}{CapEdge: true, CapProcessing: true, ProcessingClasses: map[string]state.ClassCapacity{
		mist.ProcessingClassVideoTranscode: {Total: 1, Ready: []string{"slot-1"}},
	}})

	processesJSON := `[{"process":"Livepeer","target_profiles":[{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"}],"workload":"vod","deadline_ms":30000,"min_speed":0.5,"frameworks_gateway_cluster_ids":["media-gateway"]}]`
	digest, err := mist.LivepeerJobSpecDigest(processesJSON)
	if err != nil {
		t.Fatal(err)
	}
	claims := control.TranscodeJobClaims{
		ManifestID: "processing+artifact", JobID: "job-1", AttemptOrGeneration: "2", Session: "job-1",
		NodeID: "edge-1", ClusterID: "edge-cell", TenantID: "tenant-1", SpecDigest: digest,
		AllowedGatewayClusterIDs: []string{"media-gateway"}, IssuedAt: time.Now().Unix(),
	}
	token, err := control.MintTranscodeJobToken("test-job-secret", claims)
	if err != nil {
		t.Fatal(err)
	}

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	oldDB := db
	db = mockDB
	t.Cleanup(func() { db = oldDB; _ = mockDB.Close() })
	mock.ExpectQuery(`SELECT pj\.job_id::text AS job_id[\s\S]*FROM foghorn\.processing_jobs`).
		WithArgs("job-1", "artifact").
		WillReturnRows(sqlmock.NewRows([]string{"job_id", "tenant_id", "stream_id", "processes_json", "retry_count", "processing_node_id", "status", "width", "height", "fps", "input_codec"}).
			AddRow("job-1", "tenant-1", "stream-1", processesJSON, int32(2), "edge-1", "processing", 1920, 1080, 30.0, "h264"))

	got, reason := authorizeSignedLivepeerJob(context.Background(), "processing+artifact-Ab12Cd34", livepeerAuthRequest{
		URL: "http://gateway/live/processing+artifact-Ab12Cd34/0.ts", JobToken: token, RemoteIP: "203.0.113.4",
		Source:   livepeerSource{Width: 1920, Height: 1080, FPS: 30, Codec: "h264", PixelFormat: "yuv420p"},
		Profiles: []livepeerJSONProfile{gatewayWireProfile("360p", 640, 360, 900000, 30000, 1000)},
	})
	if got == nil || reason != "" {
		t.Fatalf("authorization failed: reason=%q context=%+v", reason, got)
	}
	if got.TenantID != "tenant-1" || got.StreamID != "stream-1" || got.NodeID != "edge-1" || got.SpecDigest != digest || got.Workload != "vod" || got.DeadlineMs != 30000 || got.MinSpeed != 0.5 || len(got.Profiles) != 1 {
		t.Fatalf("unexpected canonical context: %+v", got)
	}

	// A self-hosted edge may omit its observed profiles, but it may not replace
	// the canonical profile values embedded in the signed job spec.
	mock.ExpectQuery(`SELECT pj\.job_id::text AS job_id[\s\S]*FROM foghorn\.processing_jobs`).
		WithArgs("job-1", "artifact").
		WillReturnRows(sqlmock.NewRows([]string{"job_id", "tenant_id", "stream_id", "processes_json", "retry_count", "processing_node_id", "status", "width", "height", "fps", "input_codec"}).
			AddRow("job-1", "tenant-1", "stream-1", processesJSON, int32(2), "edge-1", "processing", 1920, 1080, 30.0, "h264"))
	got, reason = authorizeSignedLivepeerJob(context.Background(), "processing+artifact-Ab12Cd34", livepeerAuthRequest{
		URL: "http://gateway/live/processing+artifact-Ab12Cd34/0.ts", JobToken: token, RemoteIP: "203.0.113.4",
		Source:   livepeerSource{Width: 1920, Height: 1080, FPS: 30, Codec: "h264", PixelFormat: "yuv420p"},
		Profiles: []livepeerJSONProfile{{"name": "360p", "bitrate": 1, "height": 360, "profile": "H264ConstrainedHigh"}},
	})
	if got != nil || reason != authRejectSpecMismatch {
		t.Fatalf("modified client profiles were not rejected: reason=%q context=%+v", reason, got)
	}

	mock.ExpectQuery(`SELECT pj\.job_id::text AS job_id[\s\S]*FROM foghorn\.processing_jobs`).
		WithArgs("job-1", "artifact").
		WillReturnRows(sqlmock.NewRows([]string{"job_id", "tenant_id", "stream_id", "processes_json", "retry_count", "processing_node_id", "status", "width", "height", "fps", "input_codec"}).
			AddRow("job-1", "tenant-1", "stream-1", processesJSON, int32(2), "edge-1", "processing", 1920, 1080, 30.0, "h264"))
	got, reason = authorizeSignedLivepeerJob(context.Background(), "processing+artifact-Ab12Cd34", livepeerAuthRequest{
		URL: "http://gateway/live/processing+artifact-Ab12Cd34/0.ts", JobToken: token, RemoteIP: "203.0.113.4",
		Source: livepeerSource{Width: 1280, Height: 720, FPS: 30, Codec: "h264", PixelFormat: "yuv420p"},
	})
	if got != nil || reason != authRejectSourceMismatch {
		t.Fatalf("modified source media was not rejected: reason=%q context=%+v", reason, got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorizeSignedLivepeerJobRejectsInvalidTokenBeforeDatabaseLookup(t *testing.T) {
	useFoghornConfig(t, &appconfig.Foghorn{BalancerCapabilitySecret: "test-job-secret"})
	oldLogger := logger
	logger = logging.NewLogger()
	t.Cleanup(func() { logger = oldLogger })
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	oldDB := db
	db = mockDB
	t.Cleanup(func() { db = oldDB; _ = mockDB.Close() })

	got, reason := authorizeSignedLivepeerJob(context.Background(), "processing+secret-artifact", livepeerAuthRequest{
		URL: "http://gateway/live/processing+secret-artifact/0.ts", JobToken: "attacker-controlled", RemoteIP: "203.0.113.4",
	})
	if got != nil || reason != authRejectInvalidToken+"_"+control.TranscodeTokenCheckFormat {
		t.Fatalf("invalid token result: reason=%q context=%+v", reason, got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("invalid token reached the database: %v", err)
	}
}

func TestLivepeerAuthResponseHasExactConsumerKeys(t *testing.T) {
	encoded, err := json.Marshal(livepeerAuthResponse{})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	want := []string{"manifestID", "tenantID", "streamID", "profiles", "workload", "deadlineMs", "minSpeed", "authorizedEdgeNodeID", "specDigest"}
	if len(got) != len(want) {
		t.Fatalf("response keys=%v", got)
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			t.Fatalf("response missing %s: %s", key, encoded)
		}
	}
}

func TestLivepeerProfilesFromProcessesJSONNormalizesMistLivepeerProfiles(t *testing.T) {
	processesJSON := `[{"process":"AV","codec":"AAC","track_select":"audio=all&video=none&subtitle=none"},{"process":"Livepeer","source_track":"maxbps","track_select":"video=maxbps","hardcoded_broadcasters":"[{\"address\":\"https://livepeer.example\"}]","target_profiles":[{"name":"360p","bitrate":900000,"fps":0,"height":360,"profile":"H264ConstrainedHigh","track_inhibit":"video=<640x360"},{"name":"480p","bitrate":1600000,"fps":0,"height":480,"profile":"H264ConstrainedHigh","track_inhibit":"video=<850x480"}]}]`

	got := mist.LivepeerProfilesFromProcessesJSON(processesJSON, mist.SourceMediaInfo{
		Width:  2718,
		Height: 1750,
		FPS:    24,
	})
	if len(got) != 2 {
		t.Fatalf("expected 2 profiles, got %d: %#v", len(got), got)
	}
	want := []livepeerJSONProfile{
		{
			"name":    "360p",
			"bitrate": float64(900000),
			"fps":     24000,
			"fpsDen":  1000,
			"height":  360,
			"width":   560,
			"profile": "H264ConstrainedHigh",
			"gop":     "0.0",
		},
		{
			"name":    "480p",
			"bitrate": float64(1600000),
			"fps":     24000,
			"fpsDen":  1000,
			"height":  480,
			"width":   746,
			"profile": "H264ConstrainedHigh",
			"gop":     "0.0",
		},
	}
	assertJSONEqual(t, want, got)
	if _, ok := got[0]["track_inhibit"]; ok {
		t.Fatal("expected non-matching track_inhibit to be removed before auth response")
	}
}

func TestLivepeerProfilesFromProcessesJSONDropsInhibitedProfiles(t *testing.T) {
	processesJSON := `[{"process":"Livepeer","source_track":"maxbps","track_select":"video=maxbps","target_profiles":[{"name":"1080p","bitrate":6500000,"fps":0,"height":1080,"profile":"H264ConstrainedHigh","track_inhibit":"video=<1920x1080"}]}]`

	got := mist.LivepeerProfilesFromProcessesJSON(processesJSON, mist.SourceMediaInfo{
		Width:  640,
		Height: 360,
		FPS:    30,
	})
	if len(got) != 0 {
		t.Fatalf("expected inhibited profile to be dropped, got %#v", got)
	}
}

func assertJSONEqual(t *testing.T, want, got interface{}) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("json mismatch\nwant: %s\n got: %s", wantJSON, gotJSON)
	}
}

// The gateway forwards Mist's push target with one of Mist's two encoding
// layers left: the webhook URL carries live%252b<name>-<suffix>. Every form a
// hop can deliver must authorize against a token minted for live+<name>.
// gatewayWireProfile is one profile as go-livepeer's auth webhook sends it: Mist's
// profile decoded into lpms' ffmpeg.JsonProfile and re-encoded, so every
// JsonProfile field is present, zero-valued where Mist set nothing.
func gatewayWireProfile(name string, width, height, bitrate, fps, fpsDen int) livepeerJSONProfile {
	return livepeerJSONProfile{
		"name": name, "width": width, "height": height, "bitrate": bitrate, "fps": fps, "fpsDen": fpsDen,
		"profile": "H264ConstrainedHigh", "gop": "0.0", "encoder": "", "colorDepth": 0, "chromaFormat": 0, "quality": 0,
	}
}

func TestHandleLivepeerAuthAcceptsGatewayWireEncodedManifest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sm := configureLivepeerAuthNode(t, true, true, false)
	processesJSON := `[{"process":"Livepeer","target_profiles":[{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"}],"workload":"live","deadline_ms":1000,"min_speed":1,"frameworks_gateway_cluster_ids":["media-gateway"]}]`
	digest, err := mist.LivepeerJobSpecDigest(processesJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.UpdateStreamFromBuffer("live+stream", "stream", "edge-1", "tenant-1", "FULL", ""); err != nil {
		t.Fatal(err)
	}
	sm.SetStreamStreamID("stream", "stream-id")
	if _, err := sm.BindStreamLivepeerAuth("stream", processesJSON, digest, "state:generation-1"); err != nil {
		t.Fatal(err)
	}
	token := mintLivepeerAuthToken(t, control.TranscodeJobClaims{
		ManifestID: "live+stream", AttemptOrGeneration: "state:generation-1", Session: "state:generation-1", SpecDigest: digest,
	})
	post := func(url string) *httptest.ResponseRecorder {
		body, err := json.Marshal(livepeerAuthRequest{
			URL: url, JobToken: token, RemoteIP: "203.0.113.4",
			Source:   livepeerSource{Width: 1280, Height: 720, FPS: 30, Codec: "h264"},
			Profiles: []livepeerJSONProfile{gatewayWireProfile("360p", 640, 360, 900000, 30000, 1000)},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/livepeer/auth", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		HandleLivepeerAuth(c)
		return w
	}
	for _, url := range []string{
		"http://gw:8935/live/live%252bstream-ABCDEFGH/0.ts",
		"http://gw:8935/live/live%2Bstream-ABCDEFGH/0.ts",
		"http://gw:8935/live/live%2bstream-ABCDEFGH/0.ts",
		"http://gw:8935/live/live+stream-ABCDEFGH/0.ts",
	} {
		if w := post(url); w.Code != http.StatusOK {
			t.Errorf("%s: status=%d body=%s", url, w.Code, w.Body.String())
		}
	}
	if w := post("http://gw:8935/live/live%2zstream-ABCDEFGH/0.ts"); w.Code != http.StatusForbidden {
		t.Errorf("malformed escape: status=%d, want 403", w.Code)
	}
}

func TestVerifyLivepeerJobTokenBindsProcessingManifestFromWireURL(t *testing.T) {
	configureLivepeerAuthNode(t, true, false, true)
	token := mintLivepeerAuthToken(t, control.TranscodeJobClaims{
		ManifestID: "processing+abc123", JobID: "job-1", AttemptOrGeneration: "2", Session: "job-1", SpecDigest: strings.Repeat("a", 64),
	})
	manifestID := extractManifestID("http://gw:8935/live/processing%252babc123-ABCDEFGH/0.ts")
	if _, reason := verifyLivepeerJobToken(manifestID, token, time.Now()); reason != "" {
		t.Fatalf("processing manifest %q rejected: %s", manifestID, reason)
	}
}

func TestExtractManifestID(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"http://gw:8935/live/abc123/0.ts", "abc123"},
		{"http://gw:8935/live/abc123/segment-12.ts", "abc123"},
		{"/live/foo/bar.ts", "foo"},
		{"http://gw:8935/live/live%252bname-ABCDEFGH/0.ts", "live+name-ABCDEFGH"},
		{"http://gw:8935/live/live%2Bname-ABCDEFGH/0.ts", "live+name-ABCDEFGH"},
		{"http://gw:8935/live/live%zzname/0.ts", ""},
		{"http://gw:8935/notlive/abc/0.ts", ""},
		{"", ""},
		{"://broken", ""},
	}
	for _, tc := range cases {
		got := extractManifestID(tc.raw)
		if got != tc.want {
			t.Errorf("extractManifestID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// A Livepeer process omits a profile whose track_retain picked an original
// track. Foghorn accepts that subset of the signed spec, answers with exactly
// the profiles the gateway transcodes, and still refuses a gateway that drops
// a profile the spec did not mark retainable.
func TestFinishLivepeerAuthorizationAcceptsRetainedProfileSubset(t *testing.T) {
	retain := mist.RetainSelector(mist.RetainRung{ShortSide: 1080, Bitrate: 7800000})
	spec := `[{"process":"Livepeer","workload":"vod","target_profiles":[` +
		`{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"},` +
		`{"name":"1080p","bitrate":7800000,"height":1080,"profile":"H264ConstrainedHigh","track_retain":"` + retain + `"}]}]`
	request := livepeerAuthRequest{
		Source: livepeerSource{Width: 1920, Height: 1080, FPS: 30, Codec: "h264"},
		Profiles: []livepeerJSONProfile{{"name": "360p", "bitrate": 900000, "width": 640, "height": 360,
			"fps": 30000, "fpsDen": 1000, "profile": "H264ConstrainedHigh", "gop": "0.0"}},
	}
	claims := control.TranscodeJobClaims{NodeID: "edge-1", SpecDigest: strings.Repeat("a", 64)}
	got, reason := finishLivepeerAuthorization("processing+job", request, claims, &LivepeerAuthContext{ProcessesJSON: spec})
	if got == nil || reason != "" {
		t.Fatalf("retained 1080p omission rejected: reason=%q", reason)
	}
	if len(got.Profiles) != 1 || got.Profiles[0]["name"] != "360p" {
		t.Fatalf("authorized profiles = %v, want only 360p", got.Profiles)
	}
	encoded, err := json.Marshal(got.Profiles)
	if err != nil || strings.Contains(string(encoded), "track_retain") {
		t.Fatalf("auth response profiles carry track_retain: %s", encoded)
	}

	request.Profiles = []livepeerJSONProfile{{"name": "1080p", "bitrate": 7800000, "width": 1920, "height": 1080,
		"fps": 30000, "fpsDen": 1000, "profile": "H264ConstrainedHigh", "gop": "0.0"}}
	got, reason = finishLivepeerAuthorization("processing+job", request, claims, &LivepeerAuthContext{ProcessesJSON: spec})
	if got != nil || reason != authRejectSpecMismatch {
		t.Fatalf("omitted non-retainable 360p accepted: reason=%q context=%+v", reason, got)
	}
}

// postLiveLivepeerAuth binds a live stream to a single follow-the-source 360p rung
// (Mist reporting streamDetails for its tracks) and posts one gateway auth request.
func postLiveLivepeerAuth(t *testing.T, streamDetails string, source livepeerSource, observed livepeerJSONProfile) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	sm := configureLivepeerAuthNode(t, true, true, false)
	processesJSON := `[{"process":"Livepeer","target_profiles":[{"name":"360p","bitrate":900000,"fps":0,"height":360,"profile":"H264ConstrainedHigh"}],"workload":"live","deadline_ms":1000,"min_speed":1,"frameworks_gateway_cluster_ids":["media-gateway"]}]`
	digest, err := mist.LivepeerJobSpecDigest(processesJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err = sm.UpdateStreamFromBuffer("live+stream", "stream", "edge-1", "tenant-1", "FULL", streamDetails); err != nil {
		t.Fatal(err)
	}
	sm.SetStreamStreamID("stream", "stream-id")
	if _, err = sm.BindStreamLivepeerAuth("stream", processesJSON, digest, "state:generation-1"); err != nil {
		t.Fatal(err)
	}
	token := mintLivepeerAuthToken(t, control.TranscodeJobClaims{
		ManifestID: "live+stream", AttemptOrGeneration: "state:generation-1", Session: "state:generation-1", SpecDigest: digest,
	})
	body, err := json.Marshal(livepeerAuthRequest{
		URL: "http://gw:8935/live/live%252bstream-ABCDEFGH/0.ts", JobToken: token, RemoteIP: "203.0.113.4",
		Source: source, Profiles: []livepeerJSONProfile{observed},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/livepeer/auth", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	HandleLivepeerAuth(c)
	return w
}

// The gateway reports lpms' r_frame_rate as the source rate: 29.97/59.94 for
// NTSC sources and 90000 (the 90 kHz timebase) for variable-rate sources. A rung
// that sets no fps is authorised for Mist's passthrough request (0), Mist's 25 fps
// fallback for a track of unknown rate, and the rate Mist reported for the track,
// and the gateway is told to pass the source rate through rather than encode at
// its own probe.
func TestHandleLivepeerAuthFollowSourceRungIgnoresGatewayRate(t *testing.T) {
	trackDetails := `{"video_H264_1280x720_29fps_1":{"codec":"H264","fpks":29970,"width":1280,"height":720}}`
	for _, gatewayFPS := range []float64{90000, 29.97, 59.94} {
		for _, requested := range [][2]int{{0, 0}, {25000, 1000}, {29970, 1000}} {
			t.Run(fmt.Sprintf("gateway %v fps, requested %d/%d", gatewayFPS, requested[0], requested[1]), func(t *testing.T) {
				w := postLiveLivepeerAuth(t, trackDetails, livepeerSource{Width: 1280, Height: 720, FPS: gatewayFPS, Codec: "h264"},
					gatewayWireProfile("360p", 640, 360, 900000, requested[0], requested[1]))
				if w.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
				}
				var resp livepeerAuthResponse
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if len(resp.Profiles) != 1 {
					t.Fatalf("profiles = %v", resp.Profiles)
				}
				if fps, _ := resp.Profiles[0]["fps"].(float64); fps != 0 {
					t.Fatalf("authorised fps %v/%v, want 0 (passthrough)", resp.Profiles[0]["fps"], resp.Profiles[0]["fpsDen"])
				}
			})
		}
	}
}

// The webhook is public: its reply must not tell a caller which check refused
// the job. The log names the check.
func TestHandleLivepeerAuthRefusalHidesReason(t *testing.T) {
	logs := captureHandlerLogs(t)
	w := postLiveLivepeerAuth(t, "", livepeerSource{Width: 1280, Height: 720, FPS: 30, Codec: "h264"},
		gatewayWireProfile("360p", 640, 360, 1800000, 30000, 1000))
	if w.Code != http.StatusForbidden {
		t.Fatalf("doubled bitrate status=%d body=%s", w.Code, w.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["error"] != "not authorized" {
		t.Fatalf("refusal body = %s, want only the generic refusal", w.Body.String())
	}
	if !strings.Contains(logs.String(), authRejectSpecMismatch) {
		t.Fatalf("the log must name the failed check: %s", logs)
	}
}

// The gateway's source fps is lpms' r_frame_rate, which for a variable-rate
// source reads the stream timebase (90000 for MPEG-TS, 1000 for FLV) and for an
// unprobed one reads 0. Neither measures the frame rate, so a processing job
// whose recorded rate is 29.97 is not refused on it; a real rate that differs
// and every other source field still refuse.
func TestFinishLivepeerAuthorizationProcessingSourceIgnoresTimebaseRate(t *testing.T) {
	spec := `[{"process":"Livepeer","workload":"vod","target_profiles":[{"name":"360p","bitrate":900000,"height":360,"profile":"H264ConstrainedHigh"}]}]`
	expected := livepeerSource{Width: 1920, Height: 1080, FPS: 29.97, Codec: "h264"}
	claims := control.TranscodeJobClaims{NodeID: "edge-1", SpecDigest: strings.Repeat("a", 64)}
	authorize := func(source livepeerSource) (*LivepeerAuthContext, string) {
		want := expected
		return finishLivepeerAuthorization("processing+job", livepeerAuthRequest{
			Source:   source,
			Profiles: []livepeerJSONProfile{gatewayWireProfile("360p", 640, 360, 900000, 0, 0)},
		}, claims, &LivepeerAuthContext{ProcessesJSON: spec, ExpectedSource: &want})
	}
	for _, fps := range []float64{90000, 1000, 0, 29.97} {
		if got, reason := authorize(livepeerSource{Width: 1920, Height: 1080, FPS: fps, Codec: "h264"}); got == nil {
			t.Errorf("gateway source %v fps against a recorded 29.97 fps refused: %s", fps, reason)
		}
	}
	for name, source := range map[string]livepeerSource{
		"different real rate":          {Width: 1920, Height: 1080, FPS: 59.94, Codec: "h264"},
		"timebase rate, other width":   {Width: 1280, Height: 1080, FPS: 90000, Codec: "h264"},
		"timebase rate, other height":  {Width: 1920, Height: 720, FPS: 90000, Codec: "h264"},
		"timebase rate, other codec":   {Width: 1920, Height: 1080, FPS: 90000, Codec: "hevc"},
		"unknown rate, other geometry": {Width: 640, Height: 360, FPS: 0, Codec: "h264"},
	} {
		if got, reason := authorize(source); got != nil || reason != authRejectSourceMismatch {
			t.Errorf("%s accepted: reason=%q", name, reason)
		}
	}
}
