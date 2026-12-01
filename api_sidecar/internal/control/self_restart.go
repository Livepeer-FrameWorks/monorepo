package control

import (
	"errors"
	"os"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"google.golang.org/protobuf/proto"
)

var (
	restartHelmsman = scheduleSelfRestart
	// restartResultRetry is how often a result that is only in memory is sent
	// again while a restart waits for it.
	restartResultRetry = 10 * time.Second
	// restartResultLimit is how long a restart waits for such a result. After
	// it, the result is stored if that works within restartStoreLimit, and
	// Helmsman restarts either way: the new program may hold a needed fix.
	restartResultLimit = 10 * time.Minute
	restartStoreLimit  = 10 * time.Second
	// selfRestartAnnounceLimit bounds the announcement before the exit.
	selfRestartAnnounceLimit = 10 * time.Second
	announceSelfRestart      = AnnounceRestart
	exitForSelfRestart       = os.Exit
	// storeResultForRestart is replaced in tests.
	storeResultForRestart = enqueueDurableOutbox
	// resultsBeforeRestart are the update results that a restart waits for.
	// outboxMu guards it.
	resultsBeforeRestart = map[*ipcpb.ControlMessage]logging.Logger{}
)

// deliverDesiredStateResult sends the result of an update, and restarts
// Helmsman after it if the update replaced its program. A restart would lose a
// result that is only in memory, so then it waits until the result has been
// sent or has been pushed out of memory, up to restartResultLimit. Without the
// restart the new program would never run.
func deliverDesiredStateResult(msg *ipcpb.ControlMessage, restart bool, logger logging.Logger, send func(*ipcpb.ControlMessage) error) {
	if restart {
		// Before the result can get into memory, from where any reconnect sends it.
		outboxMu.Lock()
		resultsBeforeRestart[msg] = logger
		outboxMu.Unlock()
		// On its own timer, from before the first attempt, because sending and
		// storing can both block.
		time.AfterFunc(restartResultLimit, func() { restartWithoutDelivery(msg, logger) })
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

// restartWithoutDelivery ends the wait for a result that was not delivered in
// time. It tries to store the result once: each try that fails late can leave a
// copy behind. Foghorn may get the result twice if it is also being sent.
func restartWithoutDelivery(msg *ipcpb.ControlMessage, logger logging.Logger) {
	if !restartWaitsFor(msg) {
		return
	}
	stored := make(chan error, 1)
	go func(store func(*ipcpb.ControlMessage) error) {
		stored <- store(proto.CloneOf(msg))
	}(storeResultForRestart)
	err := errors.New("storing it took too long")
	select {
	case err = <-stored:
	case <-time.After(restartStoreLimit):
	}
	if logger != nil && restartWaitsFor(msg) {
		entry := logger.WithField("request_id", msg.GetRequestId())
		if err != nil {
			entry.WithError(err).Error("Restarting Helmsman without its update result, which was neither delivered nor stored in time")
		} else {
			entry.Warn("Restarting Helmsman before its update result is delivered; the result is stored and is sent after the restart")
		}
	}
	restartAfterResult(msg)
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
