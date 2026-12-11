package handlers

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

// The health poller and its gRPC watcher run in the process's worker set and return when it stops, so neither is
// left to write a verdict through the database pool the process closes next.
func TestHealthPollerStopsWithTheWorkerSet(t *testing.T) {
	mockDB, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mockDB.Close() })
	Init(mockDB, logging.NewLogger())
	// StartHealthPoller installs the process-wide probe client and refresh bound; later tests expect the defaults.
	previousProbe, previousRefresh := currentHealthProbe.Load(), healthRefreshAfterSeconds.Load()
	t.Cleanup(func() {
		currentHealthProbe.Store(previousProbe)
		healthRefreshAfterSeconds.Store(previousRefresh)
	})

	workers := fwserver.NewWorkers()
	StartHealthPoller(workers, HealthPollerConfig{
		PollIntervalSeconds: 3600, TimeoutMS: 100, GRPCWatch: true, WatchRefreshSeconds: 3600,
	})
	markers := []string{"handlers.StartHealthPoller.func", "handlers.runGrpcHealthWatchers"}
	for deadline := time.Now().Add(5 * time.Second); pollerGoroutines(markers) == ""; {
		if time.Now().After(deadline) {
			t.Fatal("the health poller did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatalf("the health poller did not return after its context was cancelled:\n%s", pollerGoroutines(markers))
	}
	if leftover := pollerGoroutines(markers); leftover != "" {
		t.Fatalf("the health poller outlived the stopped worker set:\n%s", leftover)
	}
}

// pollerGoroutines returns the stacks of the running goroutines that have a frame matching one of markers.
func pollerGoroutines(markers []string) string {
	buf := make([]byte, 1<<24)
	buf = buf[:runtime.Stack(buf, true)]
	var matched []string
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "TestHealthPollerStopsWithTheWorkerSet") {
			continue
		}
		for _, marker := range markers {
			if strings.Contains(stack, marker) {
				matched = append(matched, stack)
				break
			}
		}
	}
	return strings.Join(matched, "\n\n")
}
