package control

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func restartRequest(version string) *ipcpb.HelmsmanRestartRequest {
	return &ipcpb.HelmsmanRestartRequest{HelmsmanVersion: version, TargetRelease: "stable:v2"}
}

// Foghorn's restart request restarts Helmsman only when this process installed
// that Helmsman version and does not run it yet, and only once.
func TestRestartRequestOnlyRestartsAPendingHelmsman(t *testing.T) {
	resetSelfRestart(t)
	var restarts atomic.Int32
	prevRestart, prevPending := restartHelmsman, helmsmanRestartPendingFor
	restartHelmsman = func(logging.Logger) { restarts.Add(1) }
	installed := ""
	helmsmanRestartPendingFor = func(version string) bool { return installed != "" && version == installed }
	t.Cleanup(func() { restartHelmsman, helmsmanRestartPendingFor = prevRestart, prevPending })

	wait := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for restarts.Load() != want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		if got := restarts.Load(); got != want {
			t.Fatalf("restarts = %d, want %d", got, want)
		}
	}

	handleHelmsmanRestartRequest(nil, "attempt-1", restartRequest("v2"))
	wait(0)
	installed = "v3"
	handleHelmsmanRestartRequest(nil, "attempt-1", restartRequest("v2"))
	wait(0)
	installed = "v2"
	handleHelmsmanRestartRequest(nil, "attempt-1", restartRequest("v2"))
	wait(1)
	handleHelmsmanRestartRequest(nil, "attempt-1", restartRequest("v2"))
	wait(1)
}
