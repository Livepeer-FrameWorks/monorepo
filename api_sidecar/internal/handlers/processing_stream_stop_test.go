package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// Mist keeps a stopped stream in active_streams until its sessions' statistics
// expire, about 17 s after the input exits (staging 2026-11-27: the input of
// processing+20261127164234e49f5db1b95d9331 closed at 16:42:43.7 and the
// controller dropped it at 16:43:00.8). The entry reads "Offline" with no
// input PID in that window.
func lingeringStoppedEntry() map[string]interface{} {
	return map[string]interface{}{"status": "Offline", "pid": nil, "inputs": float64(1), "outputs": float64(3)}
}

func TestProcessingStreamPresenceStoppedGenerationStillInStatistics(t *testing.T) {
	name := "processing+lingering"
	for _, tc := range []struct {
		what   string
		entry  map[string]interface{}
		active bool
	}{
		{"offline with no input pid", lingeringStoppedEntry(), false},
		{"offline with an empty pid list", map[string]interface{}{"status": "Offline", "pid": []interface{}{}}, false},
		{"numeric offline marker", map[string]interface{}{"status": float64(6), "pid": nil}, false},
		{"offline while an input pid page remains", map[string]interface{}{"status": "Offline", "pid": []interface{}{float64(4242)}}, true},
		{"offline without a pid field", map[string]interface{}{"status": "Offline"}, true},
		{"shutting down", map[string]interface{}{"status": "Shutting down", "pid": nil}, true},
		{"online", map[string]interface{}{"status": "Online", "pid": []interface{}{float64(4242)}}, true},
		{"unknown status", map[string]interface{}{"status": "Invalid / Unknown", "pid": nil}, true},
	} {
		resp := map[string]interface{}{"active_streams": map[string]interface{}{name: tc.entry}}
		known, active := processingStreamPresence(resp, name)
		if !known || active != tc.active {
			t.Errorf("%s: presence = known %v, active %v; want known, active %v", tc.what, known, active, tc.active)
		}
	}
}

func lingeringStatisticsServer(t *testing.T, stream string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authorize":{"status":"OK"},"active_streams":{"` + stream + `":{"status":"Offline","pid":null,"inputs":1,"outputs":3}}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestWaitStoppedDoesNotWaitForSessionStatisticsExpiry(t *testing.T) {
	const stream = "processing+lingering-wait"
	client := mist.NewClient(discardLog().Logger, mist.ClientConfig{})
	client.BaseURL = lingeringStatisticsServer(t, stream).URL
	done := make(chan bool, 1)
	go func() { done <- waitProcessingStreamStopped(client, stream, processingStreamStopTimeout) }()
	select {
	case stopped := <-done:
		if !stopped {
			t.Fatal("an offline stream without an input was reported still running")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop confirmation waited on Mist's session statistics instead of the stream state")
	}
}

// The terminal processing result is published only after the memory
// reservation is released, so this wait is the edge-to-Foghorn result latency.
func TestFinishProcessingMemoryReleasesOnceStreamIsOffline(t *testing.T) {
	isolateProcessingOverrideState(t)
	const stream, job = "processing+lingering-reservation", "lingering-reservation"
	if err := setProcessingProcessOverride(stream, processingSourceProbePolicy, job, time.Now().Add(time.Hour), 256*memoryMiB); err != nil {
		t.Fatal(err)
	}
	client := mist.NewClient(discardLog().Logger, mist.ClientConfig{})
	client.BaseURL = lingeringStatisticsServer(t, stream).URL
	done := make(chan struct{})
	go func() {
		(&ProcessingJobHandler{}).finishProcessingMemory(discardLog(), client, stream, job)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("memory release (and the terminal result behind it) waited on Mist's session statistics")
	}
	processingProcessOverridesMu.Lock()
	defer processingProcessOverridesMu.Unlock()
	if processingOverrideRecords[stream].MemoryBytes != 0 {
		t.Fatalf("stopped stream kept its reservation: %d bytes", processingOverrideRecords[stream].MemoryBytes)
	}
}
