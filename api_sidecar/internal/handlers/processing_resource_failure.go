package handlers

import (
	"errors"
	"fmt"
)

// Processing processes use code 1 for transient runtime failures. A signal
// kill also says nothing about the source's validity, even with restart disabled.
func retryableProcessingExit(evt ProcessExitEvent) bool {
	// Livepeer exits have their own local fallback. Keeping them as resource
	// failures would bypass that fallback before the queued exit is consumed.
	// A process the Mist supervisor stopped did not fail, whatever exit code it
	// ended with (supervisorStoppedProcess).
	if evt.ProcessType == "Livepeer" || supervisorStoppedProcess(evt) {
		return false
	}
	var oom *processingOOMError
	if errors.As(processingExitError(evt), &oom) {
		return true
	}
	return isCriticalProcess(evt) && (evt.ExitCode == -9 || evt.ExitCode == 137 || evt.ExitCode == 1)
}

// supervisorStoppedProcess reports a PROCESS_EXIT for a process the Mist
// supervisor stopped on purpose. Mist reports it as "stopped" with the exit code
// the process ended with: 0, 1 when it failed while stopping, or a SIGKILL when
// it outlived its stop timeout.
func supervisorStoppedProcess(evt ProcessExitEvent) bool {
	return evt.Status == "stopped"
}

type processingResourceError struct{ event ProcessExitEvent }

func (e *processingResourceError) Error() string {
	return fmt.Sprintf("%s process requires a fresh attempt (exit %d): %s", e.event.ProcessType, e.event.ExitCode, e.event.Reason)
}

// Terminal triggers can arrive before their queued PROCESS_EXIT is consumed.
// Retaining the exit beside the listener prevents that ordering from turning
// a node failure into a permanent missing-rendition failure.
func processingResourceFailure(stream string, ignored map[string]int) error {
	processExitListenersMu.Lock()
	defer processExitListenersMu.Unlock()
	for _, evt := range processResourceFailures[stream] {
		if !shouldIgnoreProcessExit(evt, ignored) {
			return processingExitError(evt)
		}
	}
	return nil
}

func clearProcessingResourceFailures(stream string) {
	processExitListenersMu.Lock()
	delete(processResourceFailures, stream)
	processExitListenersMu.Unlock()
}
