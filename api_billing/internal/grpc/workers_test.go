package grpc

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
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
	// A Decklog client, even a disabled one, keeps the billing event outbox worker running.
	decklog, err := decklogclient.NewBatchedClient(decklogclient.BatchedClientConfig{Optional: true}, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	s := NewPurserServer(db, logging.NewLogger(), nil, nil, nil, nil, nil, decklog, nil, nil)
	workers := fwserver.NewWorkers()
	buildCtx, cancelBuild := context.WithCancel(t.Context())
	s.startWorkers(buildCtx, workers)
	const marker = "internal/grpc.(*PurserServer)."
	for deadline := time.Now().Add(5 * time.Second); serverGoroutines(marker) == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no Purser worker started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelBuild()
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatal("a Purser worker did not return after its context was cancelled")
	}
	if leftover := serverGoroutines(marker); leftover != "" {
		t.Fatalf("a Purser worker outlived the stopped worker set:\n%s", leftover)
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
