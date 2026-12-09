package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func resetMistPackageProofRequestsForTest(t *testing.T) {
	t.Helper()
	reset := func() {
		mistProofRequests.Lock()
		mistProofRequests.last = make(map[string]time.Time)
		mistProofRequests.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// The warm-up of every replica reads the capability of the node's newest
// registration, so a rolled-back Helmsman's warm-up is decided as before.
func TestMistPackageProofCapabilityFollowsTheLatestRegistration(t *testing.T) {
	const nodeID = "node-proof"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	prepareLiveControlStreams(t, nodeID, 1, 2)
	register := func(proof bool) *ipcpb.Register {
		return &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1, MistRequestLogin: true, MistPackageProof: proof}
	}
	startLiveControlStream(t, register(true), nodeID, 1)
	if node := state.DefaultManager().GetNodeState(nodeID); node == nil || !node.MistPackageProofReported {
		t.Fatalf("node state after a checking Helmsman registered: %+v", node)
	}
	startLiveControlStream(t, register(false), nodeID, 2)
	if state.DefaultManager().GetNodeState(nodeID).MistPackageProofReported {
		t.Fatal("the capability stayed after a Helmsman without it registered")
	}
}

func attemptProgressRow(target, phase, attemptID string) *sqlmock.Rows {
	return sqlmock.NewRows(updateProgressColumns).
		AddRow(target, phase, nil, time.Now(), `{"mist":"v2"}`, attemptID, true, "cluster-1", 4)
}

// A Mist update's warm-up completes only with a passing check of the package
// that update installed, when the node's Helmsman reports such checks. An
// older Helmsman, or a package from before MistServer shipped its file list,
// keeps the warm-up as it was. A check that failed fails the warm-up.
func TestMistWarmupCompletesOnlyWithAPassingProofOfItsAttempt(t *testing.T) {
	t.Cleanup(SetupTestWarmupProbe(func(*http.Request, bool) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	for name, tc := range map[string]struct {
		reported  bool
		proof     *ipcpb.MistPackageProof
		wantReady bool
		wantErr   string
	}{
		"Helmsman without the check":      {reported: false, wantReady: true},
		"verified check of the attempt":   {reported: true, proof: &ipcpb.MistPackageProof{State: "verified", RequestId: "attempt-1", Version: "v2"}, wantReady: true},
		"package without a file list":     {reported: true, proof: &ipcpb.MistPackageProof{State: "no_list", RequestId: "attempt-1"}, wantReady: true},
		"no check reported yet":           {reported: true},
		"check from before this update":   {reported: true, proof: &ipcpb.MistPackageProof{State: "verified", RequestId: "attempt-0", Version: "v2"}},
		"check at Helmsman start":         {reported: true, proof: &ipcpb.MistPackageProof{State: "verified", Version: "v2"}},
		"changed file in the attempt":     {reported: true, proof: &ipcpb.MistPackageProof{State: "mismatch", RequestId: "attempt-1", FilesFailed: 1, Failures: []string{"bin/MistInHLS: missing"}}, wantErr: "bin/MistInHLS: missing"},
		"unreadable package in attempt":   {reported: true, proof: &ipcpb.MistPackageProof{State: "unreadable", RequestId: "attempt-1", Failures: []string{"share/mistserver/SHA256SUMS: line 3"}}, wantErr: "unreadable"},
		"unknown state from a later node": {reported: true, proof: &ipcpb.MistPackageProof{State: "partial", RequestId: "attempt-1"}, wantErr: "partial"},
	} {
		t.Run(name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(func() { state.ResetDefaultManagerForTests() })
			t.Cleanup(sm.Shutdown)
			mock, _ := installUpdateWarmupDoubles(t)
			ensureRegistry(t)

			notBefore := time.Now().Add(-time.Second)
			sm.SetNodeInfo("edge-1", "https://edge-1.example/view", true, nil, nil, "", "", nil)
			sm.SetNodeMistPackageProofReported("edge-1", tc.reported)
			sm.SetNodeMistPackageProof("edge-1", tc.proof)
			sm.TouchNode("edge-1", true)

			mock.ExpectQuery("GetNodeUpdateProgress").WillReturnRows(attemptProgressRow("rc:v2", "warming", "attempt-1"))
			mock.ExpectQuery("GetNodeComponentVersion").WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow("v2"))
			if tc.wantReady {
				mock.ExpectExec("UpdateNodeUpdateProgressIfUnchanged").WillReturnResult(sqlmock.NewResult(0, 1))
			}

			ready, reason, err := CompleteUpdateWarmupIfReady(context.Background(), "edge-1", "rc:v2", map[string]string{"mist": "v2"}, notBefore, nil)
			switch {
			case tc.wantErr != "":
				if err == nil || ready || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ready=%t reason=%q err=%v; want the warm-up failed naming %q", ready, reason, err, tc.wantErr)
				}
			case tc.wantReady:
				if err != nil || !ready {
					t.Fatalf("ready=%t reason=%q err=%v; want the warm-up completed", ready, reason, err)
				}
			default:
				if err != nil || ready || !strings.Contains(reason, "package proof") {
					t.Fatalf("ready=%t reason=%q err=%v; want the warm-up waiting for the package proof", ready, reason, err)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A warm-up that waits for the check of its attempt asks the Helmsman for one,
// on a connection this replica holds, once the node had time to report the
// check it makes after the install, and not more often than every interval.
func TestMistWarmupAsksForTheProofOfItsAttempt(t *testing.T) {
	ensureRegistry(t)
	previousEvery := MistPackageProofRequestEvery
	MistPackageProofRequestEvery = time.Hour
	t.Cleanup(func() { MistPackageProofRequestEvery = previousEvery })
	resetMistPackageProofRequestsForTest(t)

	if RequestMistPackageProof("edge-1", "attempt-1", time.Now().Add(-time.Minute)) {
		t.Fatal("asked without a connection here")
	}
	stream := &fakeControlStream{}
	installConn("edge-1", &conn{stream: stream, release: make(chan struct{}), registeredAt: time.Now().Add(-time.Hour)})
	if RequestMistPackageProof("edge-1", "attempt-1", time.Now()) || len(stream.sent) != 0 {
		t.Fatalf("asked right after the result, sent %v", stream.sent)
	}
	if !RequestMistPackageProof("edge-1", "attempt-1", time.Now().Add(-time.Minute)) || len(stream.sent) != 1 {
		t.Fatalf("sent %v, want one request", stream.sent)
	}
	if msg := stream.sent[0]; msg.GetRequestId() != "attempt-1" || msg.GetMistPackageProofRequest() == nil {
		t.Fatalf("sent %v, want a package proof request of attempt-1", msg)
	}
	if RequestMistPackageProof("edge-1", "attempt-1", time.Now().Add(-time.Minute)) || len(stream.sent) != 1 {
		t.Fatalf("asked again within the interval, sent %v", stream.sent)
	}
}
