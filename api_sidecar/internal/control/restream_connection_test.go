package control

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// fakeRestreamPushList stands in for Mist's push_list and records every status
// Helmsman reports for a restream target.
type fakeRestreamPushList struct {
	mu      sync.Mutex
	pushes  []mist.PushInfo
	reports []*ipcpb.PushTargetStatusReport
}

func (f *fakeRestreamPushList) set(pushes ...mist.PushInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = pushes
}

func (f *fakeRestreamPushList) states() []ipcpb.RestreamState {
	f.mu.Lock()
	defer f.mu.Unlock()
	states := make([]ipcpb.RestreamState, 0, len(f.reports))
	for _, report := range f.reports {
		states = append(states, report.GetState())
	}
	return states
}

func installFakeRestreamPushList(t *testing.T, streamName, targetURI string) *fakeRestreamPushList {
	t.Helper()
	fake := &fakeRestreamPushList{}
	originalSend, originalList, originalPeriod := sendRestreamStatus, listRestreamPushes, restreamConnectionPollPeriod
	sendRestreamStatus = func(_ context.Context, report *ipcpb.PushTargetStatusReport, _ logging.Logger) error {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.reports = append(fake.reports, report)
		return nil
	}
	listRestreamPushes = func(logging.Logger) ([]mist.PushInfo, error) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return append([]mist.PushInfo(nil), fake.pushes...), nil
	}
	restreamConnectionPollPeriod = 5 * time.Millisecond
	restreamRegistry.Lock()
	delete(restreamRegistry.streams, streamName)
	restreamRegistry.Unlock()
	t.Cleanup(func() {
		sendRestreamStatus, listRestreamPushes, restreamConnectionPollPeriod = originalSend, originalList, originalPeriod
		restreamRegistry.Lock()
		delete(restreamRegistry.streams, streamName)
		restreamRegistry.Unlock()
	})
	request := &ipcpb.ActivatePushTargets{
		TenantId: "tenant-a", StreamId: "stream-a", StreamName: streamName,
		SourceGeneration: "generation-a", TargetRevision: 1, ActivationAttempt: "attempt-a",
		Targets: []*ipcpb.PushTargetSpec{{TargetId: "target-a", Platform: "custom", TargetUri: targetURI}},
	}
	if _, result := installRestreamDesiredState(request); result != restreamInstallApplied {
		t.Fatalf("install desired state result=%v", result)
	}
	return fake
}

func waitRestreamConnectionWatchDone(t *testing.T, streamName, targetURI string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for restreamConnectionWatchActive(streamName, targetURI) {
		if time.Now().After(deadline) {
			t.Fatal("connection watch did not end")
		}
		time.Sleep(time.Millisecond)
	}
}

// PUSH_OUT_START fires before Mist's output connects, so a push still
// connecting, or refused at connect time, must never report pushing. Pushing
// is reported once Mist's push status shows the output sending media.
func TestRestreamPushOutStartReportsPushingOnlyOnceMediaIsSent(t *testing.T) {
	const (
		streamName = "live+connection-watch-media"
		targetURI  = "rtmp://edge-a:1935/live/key"
	)
	fake := installFakeRestreamPushList(t, streamName, targetURI)
	if !HandleRestreamPushOutStart(context.Background(), streamName, targetURI, logging.NewLogger()) {
		t.Fatal("managed target was not recognised")
	}
	time.Sleep(30 * time.Millisecond)
	fake.set(mist.PushInfo{ID: 41, StreamName: streamName, TargetURI: targetURI})
	time.Sleep(30 * time.Millisecond)
	fake.set(mist.PushInfo{ID: 41, StreamName: streamName, TargetURI: targetURI, Status: map[string]any{"active_ms": float64(900), "bytes": float64(3100), "media_tx": float64(0)}})
	time.Sleep(30 * time.Millisecond)
	if states := fake.states(); len(states) != 0 {
		t.Fatalf("reported %v before the output sent media", states)
	}
	fake.set(mist.PushInfo{ID: 41, StreamName: streamName, TargetURI: targetURI, Status: map[string]any{"active_ms": float64(5900), "bytes": float64(93100), "media_tx": float64(5000)}})
	waitRestreamConnectionWatchDone(t, streamName, targetURI)
	states := fake.states()
	if len(states) != 1 || states[0] != ipcpb.RestreamState_RESTREAM_STATE_PUSHING {
		t.Fatalf("reported %v, want one pushing report", states)
	}
	report := fake.reports[0]
	if report.GetTargetId() != "target-a" || report.GetReason() != ipcpb.RestreamReason_RESTREAM_REASON_CONNECTED ||
		report.GetActivationAttempt() != "attempt-a" || report.GetStartedAtMs() <= 0 {
		t.Fatalf("pushing report = %+v", report)
	}
}

func TestRestreamPushOutStartRefusedConnectionNeverReportsPushing(t *testing.T) {
	const (
		streamName = "live+connection-watch-refused"
		targetURI  = "rtmp://edge-b:1935/live/key"
	)
	fake := installFakeRestreamPushList(t, streamName, targetURI)
	originalListWindow := restreamConnectionListWindow
	restreamConnectionListWindow = 200 * time.Millisecond
	t.Cleanup(func() { restreamConnectionListWindow = originalListWindow })
	if !HandleRestreamPushOutStart(context.Background(), streamName, targetURI, logging.NewLogger()) {
		t.Fatal("managed target was not recognised")
	}
	// The output is listed while it connects, then exits on the refusal.
	fake.set(mist.PushInfo{ID: 42, StreamName: streamName, TargetURI: targetURI})
	time.Sleep(30 * time.Millisecond)
	fake.set()
	waitRestreamConnectionWatchDone(t, streamName, targetURI)
	if states := fake.states(); len(states) != 0 {
		t.Fatalf("a refused connection reported %v", states)
	}
}

// Mist retries a refused push with a new output; the watch follows the retry
// that PUSH_OUT_START announced instead of ending with the first output.
func TestRestreamPushOutStartRetryRenewsTheWatch(t *testing.T) {
	const (
		streamName = "live+connection-watch-retry"
		targetURI  = "rtmp://edge-a:1935/live/retry"
	)
	fake := installFakeRestreamPushList(t, streamName, targetURI)
	logger := logging.NewLogger()
	HandleRestreamPushOutStart(context.Background(), streamName, targetURI, logger)
	fake.set(mist.PushInfo{ID: 43, StreamName: streamName, TargetURI: targetURI})
	time.Sleep(30 * time.Millisecond)
	HandleRestreamPushOutStart(context.Background(), streamName, targetURI, logger)
	fake.set()
	time.Sleep(30 * time.Millisecond)
	if !restreamConnectionWatchActive(streamName, targetURI) {
		t.Fatal("the watch ended although a retry was announced")
	}
	fake.set(mist.PushInfo{ID: 44, StreamName: streamName, TargetURI: targetURI, Status: map[string]any{"media_tx": float64(1000)}})
	waitRestreamConnectionWatchDone(t, streamName, targetURI)
	if states := fake.states(); len(states) != 1 || states[0] != ipcpb.RestreamState_RESTREAM_STATE_PUSHING {
		t.Fatalf("reported %v, want one pushing report", states)
	}
}

func TestRestreamPushOutStartIgnoresUnmanagedTargets(t *testing.T) {
	const streamName = "live+connection-watch-unmanaged"
	fake := installFakeRestreamPushList(t, streamName, "rtmp://edge-a:1935/live/managed")
	if HandleRestreamPushOutStart(context.Background(), streamName, "rtmp://other.example/live/key", logging.NewLogger()) {
		t.Fatal("unmanaged target was treated as managed")
	}
	if restreamConnectionWatchActive(streamName, "rtmp://other.example/live/key") {
		t.Fatal("unmanaged target started a watch")
	}
	if states := fake.states(); len(states) != 0 {
		t.Fatalf("unmanaged target reported %v", states)
	}
}
