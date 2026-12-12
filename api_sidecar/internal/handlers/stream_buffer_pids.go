package handlers

import (
	"sync"
	"time"
)

// Mist's active_streams "pid" field lists the angel processes of a stream (the
// pull input's PPID page, the buffer's IPID page), never the buffer child that
// emits STREAM_BUFFER with its own pid in X-PID. Foghorn binds a pull session to
// that child pid, so periodic reports carry the pid of the runtime's last
// STREAM_BUFFER edge, letting a report repair a session whose edge Foghorn missed.
type streamBufferPIDEntry struct {
	pid        int64
	recordedAt time.Time
}

var streamBufferPIDs = struct {
	mu        sync.Mutex
	byRuntime map[string]streamBufferPIDEntry
}{byRuntime: make(map[string]streamBufferPIDEntry)}

func rememberStreamBufferPID(runtimeName string, pid int64, recordedAt time.Time) {
	if runtimeName == "" || pid <= 0 {
		return
	}
	streamBufferPIDs.mu.Lock()
	streamBufferPIDs.byRuntime[runtimeName] = streamBufferPIDEntry{pid: pid, recordedAt: recordedAt}
	streamBufferPIDs.mu.Unlock()
}

func currentStreamBufferPID(runtimeName string) int64 {
	streamBufferPIDs.mu.Lock()
	defer streamBufferPIDs.mu.Unlock()
	return streamBufferPIDs.byRuntime[runtimeName].pid
}

// forgetVanishedStreamBufferPIDs drops runtimes absent from an authoritative
// inventory whose read began after their edge was recorded; an edge newer than
// the read may belong to a buffer the inventory could not yet see.
func forgetVanishedStreamBufferPIDs(present map[string]struct{}, inventoryStartedAt time.Time) {
	streamBufferPIDs.mu.Lock()
	defer streamBufferPIDs.mu.Unlock()
	for runtimeName, entry := range streamBufferPIDs.byRuntime {
		if _, ok := present[runtimeName]; !ok && entry.recordedAt.Before(inventoryStartedAt) {
			delete(streamBufferPIDs.byRuntime, runtimeName)
		}
	}
}
