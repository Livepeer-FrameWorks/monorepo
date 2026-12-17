package control

import (
	"context"
	"sync"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

var (
	// localIndexRestoreBudget bounds the local segment index rebuild from disk.
	localIndexRestoreBudget = 5 * time.Minute
	// localStorageReconcileEvery is how often a connected node offers its DVR directories to the ledger again, so a
	// segment that is on disk but not stored (lost_local, an upload that failed after the stopped recording's sync
	// window) does not wait for the next control-stream reconnect.
	localStorageReconcileEvery = 30 * time.Minute

	reconcileDVRDirectories = ReconcileDVRDirectoriesAtStartup
	restoreLocalIndex       = func(ctx context.Context, basePath string, logger logging.Logger) error {
		return LocalSegmentIndexInstance(logger).RestoreFromDisk(ctx, basePath)
	}
	localStorageReconcileMu sync.Mutex
)

// ReconcileLocalStorage rebuilds the local segment index from disk, then brings the segment ledger and the on-disk
// DVR inventory into agreement (see ReconcileDVRDirectoriesAtStartup). Passes never overlap.
func ReconcileLocalStorage(basePath string, logger logging.Logger) {
	localStorageReconcileMu.Lock()
	defer localStorageReconcileMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), localIndexRestoreBudget)
	if err := restoreLocalIndex(ctx, basePath, logger); err != nil {
		logger.WithError(err).Warn("Local segment index restore-from-disk failed")
	}
	cancel()
	// Every ledger call and upload of the reconcile carries its own timeout. A pass over a node with a backlog of
	// unstored segments takes as long as their uploads do, so the pass as a whole has no deadline.
	if err := reconcileDVRDirectories(context.Background(), basePath, logger); err != nil {
		logger.WithError(err).Warn("DVR startup reconciliation failed")
	}
}

// RunLocalStorageReconcileLoop runs ReconcileLocalStorage every localStorageReconcileEvery while the control stream
// is connected, until stop closes.
func RunLocalStorageReconcileLoop(basePath string, logger logging.Logger, connected func() bool, stop <-chan struct{}) {
	ticker := time.NewTicker(localStorageReconcileEvery)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		if connected() {
			ReconcileLocalStorage(basePath, logger)
		}
	}
}
