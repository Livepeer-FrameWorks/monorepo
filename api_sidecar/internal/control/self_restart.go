package control

import (
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var (
	restartHelmsman = scheduleSelfRestart
	// restartResultRetry is how often a result that is only in memory is sent
	// again while a restart waits for it.
	restartResultRetry = 10 * time.Second
	// resultsBeforeRestart are the update results that a restart waits for.
	// outboxMu guards it.
	resultsBeforeRestart = map[*ipcpb.ControlMessage]logging.Logger{}
)

// deliverDesiredStateResult sends the result of an update, and restarts
// Helmsman after it if the update replaced its program. A restart would lose a
// result that is only in memory, so then it waits until the result has been
// sent or has been pushed out of memory. Without the restart the new program
// would never run.
func deliverDesiredStateResult(msg *ipcpb.ControlMessage, restart bool, logger logging.Logger, send func(*ipcpb.ControlMessage) error) {
	if restart {
		// Before the result can get into memory, from where any reconnect sends it.
		outboxMu.Lock()
		resultsBeforeRestart[msg] = logger
		outboxMu.Unlock()
	}
	if sendDesiredStateResult(msg, restart, logger, send) {
		restartAfterResult(msg)
		return
	}
	if !restart || !restartWaitsFor(msg) {
		return
	}
	if logger != nil {
		logger.WithField("request_id", msg.GetRequestId()).
			Error("Helmsman update is installed but not running: the restart waits for its result, which could not be stored and is only in memory")
	}
	// A reconnect sends the result. A connection that stays up does not.
	go func(retry time.Duration) {
		for restartWaitsFor(msg) {
			time.Sleep(retry)
			drainOutbox(getConnection())
		}
	}(restartResultRetry)
}

func restartWaitsFor(msg *ipcpb.ControlMessage) bool {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	_, waits := resultsBeforeRestart[msg]
	return waits
}

// restartAfterResult restarts Helmsman if that waits for msg, which has been
// sent or stored, or is lost. It does so once. The caller must not hold
// outboxMu.
func restartAfterResult(msg *ipcpb.ControlMessage) {
	outboxMu.Lock()
	logger, waits := resultsBeforeRestart[msg]
	delete(resultsBeforeRestart, msg)
	outboxMu.Unlock()
	if waits {
		restartHelmsman(logger)
	}
}
