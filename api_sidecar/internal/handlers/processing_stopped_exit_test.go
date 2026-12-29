package handlers

import (
	"fmt"
	"testing"
	"time"
)

// A MistProcAV the Mist supervisor stopped on purpose is reported as PROCESS_EXIT
// "stopped" with the exit code it ended with: 0, 1 when it failed on its way out,
// or a signal when it was killed at the end of its stop timeout. None of these is
// a resource failure or an out-of-memory kill of the job.
func TestStoppedCriticalProcessExitIsNotAResourceFailure(t *testing.T) {
	isolateProcessingOverrideState(t)
	const policy = `[{"process":"AV","codec":"H264","resolution":"x720"}]`
	for _, code := range []int{0, 1, -9, 137} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			stream := fmt.Sprintf("processing+stopped-exit-%d", code)
			job := fmt.Sprintf("stopped-exit-%d", code)
			if err := setProcessingProcessOverride(stream, policy, job, time.Now().Add(time.Hour), 256*memoryMiB); err != nil {
				t.Fatal(err)
			}
			old := processingOOMCounter
			processingOOMCounter = func(string) (uint64, bool) { return 9, true }
			t.Cleanup(func() { processingOOMCounter = old })
			processingMemoryObservations.Lock()
			processingMemoryObservations.streams[stream] = &processingMemoryObservation{peak: 400 * memoryMiB, processes: map[int]processingOOMProcess{321: {eventsPath: "fixture/memory.events", initialKills: 8, killsKnown: true}}}
			processingMemoryObservations.Unlock()
			t.Cleanup(func() {
				processingMemoryObservations.Lock()
				delete(processingMemoryObservations.streams, stream)
				processingMemoryObservations.Unlock()
			})
			processExitCh := RegisterProcessExitListener(stream)
			t.Cleanup(func() { UnregisterProcessExitListener(stream) })

			evt := ProcessExitEvent{
				StreamName: stream, ProcessType: "AV", Config: `{"process":"AV","codec":"H264"}`, PID: 321,
				ExitCode: code, BootCount: 1, Status: "stopped",
				ShortReason: "no longer in process configuration", Reason: "no longer in process configuration",
			}
			if retryableProcessingExit(evt) {
				t.Fatalf("supervisor stop with exit %d classified as a resource failure", code)
			}
			if out := processingOOMOutputs(processingExitError(evt)); out != nil {
				t.Fatalf("supervisor stop with exit %d classified as an out-of-memory kill: %v", code, out)
			}
			RouteProcessExit(evt)
			if len(processExitCh) != 1 {
				t.Fatal("stopped AV exit was not delivered to the job")
			}
			if err := processingResourceFailure(stream, nil); err != nil {
				t.Fatalf("supervisor stop with exit %d kept as a pending resource failure: %v", code, err)
			}
		})
	}
}
