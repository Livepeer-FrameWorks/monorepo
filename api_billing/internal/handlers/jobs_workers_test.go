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

// Every billing job runs in the process's worker set, so once the set has stopped no job goroutine is left to use
// the database pool the process closes next.
func TestStoppedWorkersLeaveNoBillingJob(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	jm := NewJobManager(db, logging.NewLogger(), nil, nil, nil, nil, nil, nil, nil)
	workers := fwserver.NewWorkers()
	jm.Start(workers)
	markers := []string{"handlers.(*JobManager).", "handlers.(*CryptoMonitor).", "handlers.(*GasWalletMonitor).",
		"handlers.(*X402Reconciler).", "fx.(*Syncer)."}
	for deadline := time.Now().Add(5 * time.Second); jobGoroutines(markers) == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no billing job started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !workers.Stop(stopCtx) {
		t.Fatal("a billing job did not return after its context was cancelled")
	}
	if leftover := jobGoroutines(markers); leftover != "" {
		t.Fatalf("a billing job outlived the stopped worker set:\n%s", leftover)
	}
}

// jobGoroutines returns the stacks of the running goroutines that have a frame matching one of markers.
func jobGoroutines(markers []string) string {
	buf := make([]byte, 1<<24)
	buf = buf[:runtime.Stack(buf, true)]
	var matched []string
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "TestStoppedWorkersLeaveNoBillingJob") {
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
