package control

import (
	"testing"
	"time"

	"frameworks/api_sidecar/internal/bufferpids"
)

func TestPullBufferRegistrationInventory(t *testing.T) {
	bufferpids.Reset()
	t.Cleanup(bufferpids.Reset)
	bufferpids.Remember("pull+edge", 5151, time.Now())
	for _, test := range []struct {
		name     string
		response map[string]any
		valid    bool
		want     map[string]int64
	}{
		{"missing", map[string]any{}, false, nil},
		{"empty null", map[string]any{"active_streams": nil}, true, map[string]int64{}},
		{"malformed root", map[string]any{"active_streams": "unavailable"}, false, nil},
		{"malformed pull entry", map[string]any{"active_streams": map[string]any{"pull+camera": "x"}}, false, nil},
		// Mist's "pid" lists angel processes, never the buffer identity.
		{"angel pids only are unknown", map[string]any{"active_streams": map[string]any{"pull+camera": map[string]any{"pid": []any{float64(41), float64(42)}}}}, true, map[string]int64{"pull+camera": 0}},
		{"fractional buffer pid is unknown", map[string]any{"active_streams": map[string]any{"pull+camera": map[string]any{"buffer_pid": 1.5}}}, true, map[string]int64{"pull+camera": 0}},
		{"STREAM_BUFFER pid", map[string]any{"active_streams": map[string]any{"pull+edge": map[string]any{"pid": []any{float64(41)}}}}, true, map[string]int64{"pull+edge": 5151}},
		{"direct sources only", map[string]any{"active_streams": map[string]any{"pull+z": map[string]any{"buffer_pid": float64(4242)}, "pull+a": map[string]any{"buffer_pid": float64(4343)}, "live+publisher": map[string]any{"buffer_pid": float64(4444)}, "processing+job": map[string]any{}}}, true, map[string]int64{"pull+a": 4343, "pull+z": 4242}},
	} {
		t.Run(test.name, func(t *testing.T) {
			buffers, err := pullBuffersFromRegistrationSnapshot(test.response)
			if (err == nil) != test.valid {
				t.Fatalf("buffers=%v err=%v want valid=%v", buffers, err, test.valid)
			}
			if !test.valid {
				return
			}
			got := make(map[string]int64, len(buffers))
			for i, buffer := range buffers {
				got[buffer.GetRuntimeName()] = buffer.GetBufferPid()
				if i > 0 && buffers[i-1].GetRuntimeName() >= buffer.GetRuntimeName() {
					t.Fatalf("inventory is not sorted: %v", buffers)
				}
			}
			if len(got) != len(test.want) {
				t.Fatalf("buffers = %v, want %v", got, test.want)
			}
			for name, pid := range test.want {
				if have, ok := got[name]; !ok || have != pid {
					t.Fatalf("buffers = %v, want %v", got, test.want)
				}
			}
		})
	}
}
