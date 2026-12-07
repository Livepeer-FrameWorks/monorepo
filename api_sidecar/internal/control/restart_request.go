package control

import (
	"strings"

	"frameworks/api_sidecar/internal/updater"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// helmsmanRestartPendingFor is replaced in tests.
var helmsmanRestartPendingFor = updater.HelmsmanRestartPendingFor

// handleHelmsmanRestartRequest restarts Helmsman when Foghorn asks and this
// process installed the requested Helmsman version, which does not run yet.
// Foghorn asks only after it saved that update's result, so no restart waits
// for it any more; other results that wait in memory are stored first. A
// request for another version, or one while a restart is already under way,
// changes nothing.
func handleHelmsmanRestartRequest(logger logging.Logger, requestID string, req *ipcpb.HelmsmanRestartRequest) {
	version := strings.TrimSpace(req.GetHelmsmanVersion())
	if !helmsmanRestartPendingFor(version) {
		logWithoutWaiting(logger, func() {
			logger.WithFields(logging.Fields{"request_id": requestID, "helmsman_version": version}).
				Info("Ignoring a restart request: this process installed no such Helmsman update")
		})
		return
	}
	if !selfRestartClaimed.CompareAndSwap(false, true) {
		return
	}
	others := waitingResultsInMemory(nil)
	logWithoutWaiting(logger, func() {
		logger.WithFields(logging.Fields{"request_id": requestID, "helmsman_version": version}).
			Info("Restarting into the installed Helmsman update at Foghorn's request")
	})
	go func(store func(*ipcpb.ControlMessage) error, restart func(logging.Logger)) {
		storeBeforeRestart(others, store, restartStoreLimit)
		restart(logger)
	}(storeResultForRestart, restartHelmsman)
}
