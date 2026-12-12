// Package bufferpids tracks the pid of each Mist runtime's buffer process: the
// forked child that emits STREAM_BUFFER with its own pid in X-PID, and the
// identity Foghorn binds a pull session to. Mist's active_streams "pid" field
// lists the angel processes instead (the pull input's PPID page, the buffer's
// IPID page). Mist reports the child as "buffer_pid" when it can resolve it;
// otherwise the last STREAM_BUFFER edge supplies it.
package bufferpids

import (
	"math"
	"sync"
	"time"
)

type entry struct {
	pid        int64
	recordedAt time.Time
}

var tracked = struct {
	mu        sync.Mutex
	byRuntime map[string]entry
}{byRuntime: make(map[string]entry)}

// Remember records a runtime's buffer pid observed at recordedAt.
func Remember(runtimeName string, pid int64, recordedAt time.Time) {
	if runtimeName == "" || pid <= 0 {
		return
	}
	tracked.mu.Lock()
	tracked.byRuntime[runtimeName] = entry{pid: pid, recordedAt: recordedAt}
	tracked.mu.Unlock()
}

// Current returns the runtime's recorded buffer pid, or 0 when unknown.
func Current(runtimeName string) int64 {
	tracked.mu.Lock()
	defer tracked.mu.Unlock()
	return tracked.byRuntime[runtimeName].pid
}

// ForgetVanished drops runtimes absent from an authoritative inventory whose
// read began after their pid was recorded; a pid recorded after the read began
// may belong to a buffer the inventory could not yet see.
func ForgetVanished(present map[string]struct{}, inventoryStartedAt time.Time) {
	tracked.mu.Lock()
	defer tracked.mu.Unlock()
	for runtimeName, e := range tracked.byRuntime {
		if _, ok := present[runtimeName]; !ok && e.recordedAt.Before(inventoryStartedAt) {
			delete(tracked.byRuntime, runtimeName)
		}
	}
}

// Resolve returns the buffer pid for a runtime from its active_streams entry:
// Mist's own "buffer_pid" when it is an exact positive integer, recorded for
// later reports, otherwise the recorded pid. 0 means unknown.
func Resolve(runtimeName string, streamData map[string]any, observedAt time.Time) int64 {
	if value, ok := streamData["buffer_pid"].(float64); ok && value > 0 && value <= 1<<53-1 && math.Trunc(value) == value {
		pid := int64(value)
		Remember(runtimeName, pid, observedAt)
		return pid
	}
	return Current(runtimeName)
}

// Reset clears every recorded pid. Tests use it for isolation.
func Reset() {
	tracked.mu.Lock()
	clear(tracked.byRuntime)
	tracked.mu.Unlock()
}
