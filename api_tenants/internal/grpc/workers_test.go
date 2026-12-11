package grpc

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	fwserver "github.com/Livepeer-FrameWorks/monorepo/pkg/server"
)

// Every background worker the server starts runs in the process's worker set, so once the set has stopped no
// goroutine of the server is left to use the database pool the process closes next.
func TestStoppedWorkersLeaveNoServerGoroutine(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	logger := logging.NewLogger()
	s := NewQuartermasterServer(db, logger, nil, nil, nil, nil, nil)
	peerWatchCtx, stopPeerWatches := context.WithCancel(t.Context())
	s.peerWatch.ctx, s.membershipWatch.ctx = peerWatchCtx, peerWatchCtx
	workers := fwserver.NewWorkers()
	s.startWorkers(workers, logger)
	const marker = "internal/grpc.(*QuartermasterServer)."
	for deadline := time.Now().Add(5 * time.Second); serverGoroutines(marker) == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no Quartermaster worker started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopPeerWatches()
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatalf("a Quartermaster worker did not return after its context was cancelled:\n%s", serverGoroutines(marker))
	}
	if leftover := serverGoroutines(marker); leftover != "" {
		t.Fatalf("a Quartermaster worker outlived the stopped worker set:\n%s", leftover)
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
