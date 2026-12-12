package handlers

import (
	"testing"
	"time"

	"frameworks/api_sidecar/internal/bufferpids"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func resetBufferPIDs(t *testing.T) {
	t.Helper()
	bufferpids.Reset()
	t.Cleanup(bufferpids.Reset)
}

// Mist reports "pid" as the list of angel PID pages ([pull PPID, buffer IPID]);
// the buffer child that fired STREAM_BUFFER FULL is the identity Foghorn binds.
func TestPeriodicPullReportCarriesStreamBufferPID(t *testing.T) {
	resetBufferPIDs(t)
	bufferpids.Remember("pull+camera", 4711, time.Now())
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

// After a Helmsman restart nothing is recorded; Mist's buffer_pid rebuilds it.
func TestPeriodicReportUsesMistBufferPIDAfterRestart(t *testing.T) {
	resetBufferPIDs(t)
	data := map[string]any{"pid": []any{float64(4100), float64(4200)}, "buffer_pid": float64(4711), "inputs": float64(1)}
	trigger := convertStreamAPIToMistTrigger("node", "pull+camera", "camera", data, nil, nil, 0, logging.NewLogger())
	if got := trigger.GetStreamLifecycleUpdate().GetProcessObservation().GetBufferPid(); got != 4711 {
		t.Fatalf("periodic pull report buffer pid = %d, want Mist's buffer_pid 4711", got)
	}
	if bufferpids.Current("pull+camera") != 4711 {
		t.Fatal("Mist's buffer_pid did not rebuild the recorded pid")
	}
}
