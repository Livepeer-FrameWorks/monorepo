package control

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

func stubLocalStorageReconcile(t *testing.T, reconcile func(context.Context, string, logging.Logger) error) {
	t.Helper()
	oldBudget, oldEvery, oldReconcile, oldRestore := localIndexRestoreBudget, localStorageReconcileEvery, reconcileDVRDirectories, restoreLocalIndex
	t.Cleanup(func() {
		localIndexRestoreBudget, localStorageReconcileEvery, reconcileDVRDirectories, restoreLocalIndex = oldBudget, oldEvery, oldReconcile, oldRestore
	})
	restoreLocalIndex = func(context.Context, string, logging.Logger) error { return nil }
	reconcileDVRDirectories = reconcile
}

// The reconcile heals and uploads every reappeared segment one after another; a node with thousands of them must
// not stop after the first few because the index restore's budget ran out.
func TestLocalStorageReconcileOutlivesTheIndexRestoreBudget(t *testing.T) {
	var ctxErr error
	stubLocalStorageReconcile(t, func(ctx context.Context, _ string, _ logging.Logger) error {
		time.Sleep(50 * time.Millisecond)
		ctxErr = ctx.Err()
		return nil
	})
	localIndexRestoreBudget = 10 * time.Millisecond
	ReconcileLocalStorage(t.TempDir(), logging.NewLogger())
	if ctxErr != nil {
		t.Fatalf("reconcile context ended after the index restore budget: %v", ctxErr)
	}
}

// A segment left on disk unstored is offered again while the node stays connected, without a reconnect.
func TestLocalStorageReconcileRepeatsWhileConnected(t *testing.T) {
	var runs atomic.Int32
	stubLocalStorageReconcile(t, func(context.Context, string, logging.Logger) error {
		runs.Add(1)
		return nil
	})
	localStorageReconcileEvery = 5 * time.Millisecond
	var connected atomic.Bool
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		RunLocalStorageReconcileLoop(t.TempDir(), logging.NewLogger(), connected.Load, stop)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	if n := runs.Load(); n != 0 {
		t.Fatalf("reconciled %d times while disconnected", n)
	}
	connected.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for runs.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	<-done
	if n := runs.Load(); n < 2 {
		t.Fatalf("reconciled %d times while connected, want repeated passes", n)
	}
}
