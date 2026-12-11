package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const refusedProbe = "warmup endpoint probe failed: relay request failed: address not allowed"

func resetLocalWarmupRequestsForTest(t *testing.T) {
	t.Helper()
	reset := func() {
		localWarmupRequests.Lock()
		localWarmupRequests.last = make(map[string]time.Time)
		localWarmupRequests.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// The warm-up of an edge whose address this Foghorn may not connect to ends
// on its Helmsman's passing check of its own endpoint, made for this attempt
// and release and received after the warm-up began. Foghorn never connects to
// the address. Any other check, a Helmsman that does not check, or an
// attempt without an ID keeps the refused probe as the reason.
func TestRefusedWarmupEndsOnHelmsmansLocalCheckOfItsAttempt(t *testing.T) {
	var hits atomic.Int32
	edge := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(edge.Close)
	passing := &ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v2", Ready: true, StatusCode: 200}

	for name, tc := range map[string]struct {
		reported   bool
		attemptID  string
		check      *ipcpb.LocalWarmupCheck
		checkFirst bool
		wantReady  bool
		wantReason string
		wantAsk    bool
	}{
		"passing check of the attempt":        {reported: true, attemptID: "attempt-1", check: passing, wantReady: true},
		"no check yet":                        {reported: true, attemptID: "attempt-1", wantReason: refusedProbe + "; Helmsman's local warmup check of this update pending", wantAsk: true},
		"check of an earlier attempt":         {reported: true, attemptID: "attempt-1", check: &ipcpb.LocalWarmupCheck{RequestId: "attempt-0", TargetRelease: "stable:v2", Ready: true}, wantReason: "pending", wantAsk: true},
		"check of another release":            {reported: true, attemptID: "attempt-1", check: &ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v1", Ready: true}, wantReason: "pending", wantAsk: true},
		"check from before the warm-up":       {reported: true, attemptID: "attempt-1", check: passing, checkFirst: true, wantReason: "pending", wantAsk: true},
		"failing check of the attempt":        {reported: true, attemptID: "attempt-1", check: &ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v2", StatusCode: 503, Detail: "endpoint returned HTTP 503"}, wantReason: "local warmup check failed: endpoint returned HTTP 503", wantAsk: true},
		"Helmsman that does not check":        {reported: false, attemptID: "attempt-1", check: passing, wantReason: refusedProbe},
		"attempt saved without an ID":         {reported: true, attemptID: "", check: &ipcpb.LocalWarmupCheck{TargetRelease: "stable:v2", Ready: true}, wantReason: refusedProbe},
		"Helmsman without the flag, no check": {reported: false, attemptID: "attempt-1", wantReason: refusedProbe},
	} {
		t.Run(name, func(t *testing.T) {
			hits.Store(0)
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(func() { state.ResetDefaultManagerForTests() })
			t.Cleanup(sm.Shutdown)
			mock, _ := installUpdateWarmupDoubles(t)
			ensureRegistry(t)
			resetLocalWarmupRequestsForTest(t)
			stream := &fakeControlStream{}
			installConn("edge-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})

			sm.SetNodeInfo("edge-1", edge.URL+"/view", true, nil, nil, "", "", nil)
			sm.SetNodeLocalWarmupCheckReported("edge-1", tc.reported)
			var notBefore time.Time
			if tc.checkFirst {
				sm.SetNodeLocalWarmupCheck("edge-1", tc.check)
				time.Sleep(5 * time.Millisecond)
				notBefore = time.Now()
				time.Sleep(5 * time.Millisecond)
			} else {
				notBefore = time.Now()
				time.Sleep(5 * time.Millisecond)
				sm.SetNodeLocalWarmupCheck("edge-1", tc.check)
			}
			sm.TouchNode("edge-1", true)

			mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(sqlmock.NewRows(updateProgressColumns).
				AddRow("stable:v2", "warming", nil, time.Now(), `{"helmsman":"v2"}`, tc.attemptID, false, "cluster-1", 4))
			mock.ExpectQuery("GetNodeComponentVersion").WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow("v2"))
			if tc.wantReady {
				mock.ExpectExec("UpdateNodeUpdateProgressIfUnchanged").WillReturnResult(sqlmock.NewResult(0, 1))
			}

			ready, reason, err := CompleteUpdateWarmupIfReady(context.Background(), "edge-1", "stable:v2", map[string]string{"helmsman": "v2"}, notBefore, nil)
			if err != nil || ready != tc.wantReady || !strings.Contains(reason, tc.wantReason) {
				t.Fatalf("ready=%t reason=%q err=%v; want ready=%t naming %q", ready, reason, err, tc.wantReady, tc.wantReason)
			}
			if hits.Load() != 0 {
				t.Fatalf("Foghorn connected to the refused address %d times", hits.Load())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if !tc.wantAsk {
				if len(stream.sent) != 0 {
					t.Fatalf("sent %v, want no request", stream.sent)
				}
				return
			}
			if len(stream.sent) != 1 {
				t.Fatalf("sent %v, want one local warmup check request", stream.sent)
			}
			if msg := stream.sent[0]; msg.GetRequestId() != tc.attemptID || msg.GetLocalWarmupCheckRequest().GetTargetRelease() != "stable:v2" {
				t.Fatalf("sent %v, want a local warmup check request of %s at stable:v2", msg, tc.attemptID)
			}
		})
	}
}

// A probe that reached the edge and failed decides the warm-up; a passing
// local check does not replace it.
func TestAnsweredWarmupProbeIsNotReplacedByTheLocalCheck(t *testing.T) {
	t.Cleanup(SetupTestWarmupProbe(func(*http.Request, bool) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}))
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	mock, _ := installUpdateWarmupDoubles(t)
	ensureRegistry(t)
	resetLocalWarmupRequestsForTest(t)
	stream := &fakeControlStream{}
	installConn("edge-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})

	notBefore := time.Now()
	time.Sleep(5 * time.Millisecond)
	sm.SetNodeInfo("edge-1", "https://edge-1.example/view", true, nil, nil, "", "", nil)
	sm.SetNodeLocalWarmupCheckReported("edge-1", true)
	sm.SetNodeLocalWarmupCheck("edge-1", &ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v2", Ready: true})
	sm.TouchNode("edge-1", true)
	mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(sqlmock.NewRows(updateProgressColumns).
		AddRow("stable:v2", "warming", nil, time.Now(), `{"helmsman":"v2"}`, "attempt-1", false, "cluster-1", 4))
	mock.ExpectQuery("GetNodeComponentVersion").WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow("v2"))

	ready, reason, err := CompleteUpdateWarmupIfReady(context.Background(), "edge-1", "stable:v2", map[string]string{"helmsman": "v2"}, notBefore, nil)
	if err != nil || ready || reason != "warmup endpoint returned HTTP 503" {
		t.Fatalf("ready=%t reason=%q err=%v; want the probe's HTTP 503", ready, reason, err)
	}
	if len(stream.sent) != 0 {
		t.Fatalf("sent %v, want no local warmup check request", stream.sent)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Foghorn sends no request to a plain HTTP base, so an edge advertising one
// warms up on its Helmsman's passing check of this attempt.
func TestPlainHTTPWarmupEndsOnHelmsmansLocalCheck(t *testing.T) {
	var hits atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(edge.Close)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	t.Cleanup(sm.Shutdown)
	mock, _ := installUpdateWarmupDoubles(t)
	ensureRegistry(t)
	resetLocalWarmupRequestsForTest(t)
	installConn("edge-1", &conn{stream: &fakeControlStream{}, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})

	notBefore := time.Now()
	time.Sleep(5 * time.Millisecond)
	sm.SetNodeInfo("edge-1", edge.URL+"/view", true, nil, nil, "", "", nil)
	sm.SetNodeLocalWarmupCheckReported("edge-1", true)
	sm.SetNodeLocalWarmupCheck("edge-1", &ipcpb.LocalWarmupCheck{RequestId: "attempt-1", TargetRelease: "stable:v2", Ready: true, StatusCode: 200})
	sm.TouchNode("edge-1", true)
	mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(sqlmock.NewRows(updateProgressColumns).
		AddRow("stable:v2", "warming", nil, time.Now(), `{"helmsman":"v2"}`, "attempt-1", false, "cluster-1", 4))
	mock.ExpectQuery("GetNodeComponentVersion").WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow("v2"))
	mock.ExpectExec("UpdateNodeUpdateProgressIfUnchanged").WillReturnResult(sqlmock.NewResult(0, 1))

	ready, reason, err := CompleteUpdateWarmupIfReady(context.Background(), "edge-1", "stable:v2", map[string]string{"helmsman": "v2"}, notBefore, nil)
	if err != nil || !ready {
		t.Fatalf("ready=%t reason=%q err=%v; want ready on the local check", ready, reason, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("Foghorn sent %d plain HTTP requests", hits.Load())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The replica holding the connection asks at most once every interval.
func TestLocalWarmupCheckRequestsAreSpaced(t *testing.T) {
	ensureRegistry(t)
	resetLocalWarmupRequestsForTest(t)
	previous := LocalWarmupCheckRequestEvery
	LocalWarmupCheckRequestEvery = time.Hour
	t.Cleanup(func() { LocalWarmupCheckRequestEvery = previous })

	if RequestLocalWarmupCheck("edge-1", "attempt-1", "stable:v2") {
		t.Fatal("asked without a connection here")
	}
	stream := &fakeControlStream{}
	installConn("edge-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})
	if !RequestLocalWarmupCheck("edge-1", "attempt-1", "stable:v2") || len(stream.sent) != 1 {
		t.Fatalf("sent %v, want one request", stream.sent)
	}
	if RequestLocalWarmupCheck("edge-1", "attempt-1", "stable:v2") || len(stream.sent) != 1 {
		t.Fatalf("asked again within the interval, sent %v", stream.sent)
	}
}

// The warm-up of every replica reads the capability of the node's newest
// registration, so a rolled-back Helmsman's warm-up is decided as before.
func TestLocalWarmupCheckCapabilityFollowsTheLatestRegistration(t *testing.T) {
	const nodeID = "node-local-check"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	prepareLiveControlStreams(t, nodeID, 1, 2)
	register := func(check bool) *ipcpb.Register {
		return &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1, MistRequestLogin: true, LocalWarmupCheck: check}
	}
	startLiveControlStream(t, register(true), nodeID, 1)
	if node := state.DefaultManager().GetNodeState(nodeID); node == nil || !node.LocalWarmupCheckReported {
		t.Fatalf("node state after a checking Helmsman registered: %+v", node)
	}
	startLiveControlStream(t, register(false), nodeID, 2)
	if state.DefaultManager().GetNodeState(nodeID).LocalWarmupCheckReported {
		t.Fatal("the capability stayed after a Helmsman without it registered")
	}
}
