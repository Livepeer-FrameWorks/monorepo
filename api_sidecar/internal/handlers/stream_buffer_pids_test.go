package handlers

import (
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func resetStreamBufferPIDs(t *testing.T) {
	t.Helper()
	streamBufferPIDs.mu.Lock()
	clear(streamBufferPIDs.byRuntime)
	streamBufferPIDs.mu.Unlock()
	t.Cleanup(func() {
		streamBufferPIDs.mu.Lock()
		clear(streamBufferPIDs.byRuntime)
		streamBufferPIDs.mu.Unlock()
	})
}

// Mist reports "pid" as the list of angel PID pages ([pull PPID, buffer IPID]);
// the buffer child that fired STREAM_BUFFER FULL is the identity Foghorn binds.
func TestPeriodicPullReportCarriesStreamBufferPID(t *testing.T) {
	resetStreamBufferPIDs(t)
	rememberStreamBufferPID("pull+camera", 4711, time.Now())
	data := map[string]any{"pid": []any{float64(4100), float64(4200)}, "inputs": float64(1)}
	trigger := convertStreamAPIToMistTrigger("node", "pull+camera", "camera", data, nil, nil, 0, logging.NewLogger())
	if got := trigger.GetStreamLifecycleUpdate().GetProcessObservation().GetBufferPid(); got != 4711 {
		t.Fatalf("periodic pull report buffer pid = %d, want the STREAM_BUFFER pid 4711", got)
	}
	other := convertStreamAPIToMistTrigger("node", "pull+other", "other", data, nil, nil, 0, logging.NewLogger())
	if other.GetStreamLifecycleUpdate().GetProcessObservation().BufferPid != nil {
		t.Fatal("angel pid page was reported as the buffer identity")
	}
}

func TestStreamBufferPIDsForgetOnlyEdgesOlderThanInventory(t *testing.T) {
	resetStreamBufferPIDs(t)
	inventoryStarted := time.Now()
	rememberStreamBufferPID("pull+gone", 10, inventoryStarted.Add(-time.Second))
	rememberStreamBufferPID("pull+new", 11, inventoryStarted.Add(time.Second))
	rememberStreamBufferPID("pull+kept", 12, inventoryStarted.Add(-time.Second))
	rememberStreamBufferPID("pull+bad", 0, inventoryStarted)
	forgetVanishedStreamBufferPIDs(map[string]struct{}{"pull+kept": {}}, inventoryStarted)
	if currentStreamBufferPID("pull+gone") != 0 || currentStreamBufferPID("pull+new") != 11 || currentStreamBufferPID("pull+kept") != 12 || currentStreamBufferPID("pull+bad") != 0 {
		t.Fatal("vanish pruning dropped a live buffer or kept a vanished one")
	}
}
