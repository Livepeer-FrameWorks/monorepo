package grpc

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// Every background worker the server starts runs in the process's worker set, so once the set has stopped no
// goroutine of the server is left to use the database pool the process closes next.
func TestStoppedWorkersLeaveNoServerGoroutine(t *testing.T) {
	s, _, done := newMockServer(t)
	t.Cleanup(done)
	workers := fwserver.NewWorkers()
	buildCtx, cancelBuild := context.WithCancel(t.Context())
	s.startWorkers(buildCtx, workers)
	for deadline := time.Now().Add(5 * time.Second); serverGoroutines("internal/grpc.(*CommodoreServer).") == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no Commodore worker started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelBuild()
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatal("a Commodore worker did not return after its context was cancelled")
	}
	if leftover := serverGoroutines("internal/grpc.(*CommodoreServer)."); leftover != "" {
		t.Fatalf("a Commodore worker outlived the stopped worker set:\n%s", leftover)
	}
}

// serverGoroutines returns the stacks of the running goroutines that have a frame matching marker.
func serverGoroutines(marker string) string {
	buf := make([]byte, 1<<24)
	buf = buf[:runtime.Stack(buf, true)]
	var matched []string
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, marker) && !strings.Contains(stack, "TestStoppedWorkersLeaveNoServerGoroutine") {
			matched = append(matched, stack)
		}
	}
	return strings.Join(matched, "\n\n")
}
