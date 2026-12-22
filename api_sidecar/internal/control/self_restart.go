package control

import (
	"errors"
	"os"
	"sync/atomic"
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
	exitForSelfRestart       = endForSelfRestart
	// selfRestartHandoffLimit is how long the main program has to replace this
	// process with the updated one after SelfRestartRequested closed.
	selfRestartHandoffLimit = 10 * time.Second
	selfRestartRequested    = make(chan struct{})
	exitProcess             = os.Exit
	// storeResultForRestart is replaced in tests.
	storeResultForRestart = enqueueDurableOutbox
	// selfRestartClaimed is set by whoever restarts Helmsman, so that only one
	// restart is asked for in this process. The restart always ends it.
	selfRestartClaimed atomic.Bool
	// resultsBeforeRestart are the update results that a restart waits for.
	// outboxMu guards it.
	resultsBeforeRestart = map[*ipcpb.ControlMessage]logging.Logger{}
)

// SelfRestartRequested closes when an installed Helmsman update has to replace
// this process. The main program then drains its listeners and starts the
// update.
func SelfRestartRequested() <-chan struct{} { return selfRestartRequested }

// endForSelfRestart asks the main program to start the update in this process,
// and exits if that has not happened in time: the supervisor then starts it.
func endForSelfRestart(code int) {
	close(selfRestartRequested)
	time.Sleep(selfRestartHandoffLimit)
	exitProcess(code)
}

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
	if !restartWaitsFor(msg) || !selfRestartClaimed.CompareAndSwap(false, true) {
		return
	}
	results := append([]*ipcpb.ControlMessage{msg}, waitingResultsInMemory(msg)...)
	errs := storeBeforeRestart(results, storeResultForRestart, restartStoreLimit)
	logWithoutWaiting(logger, func() {
		for i, result := range results {
			entry := logger.WithField("request_id", result.GetRequestId())
			if errs[i] != nil {
				entry.WithError(errs[i]).Error("Restarting Helmsman without storing an update result that was not delivered in time")
			} else {
				entry.Warn("Restarting Helmsman before an update result is delivered; the result is stored and is sent after the restart")
			}
		}
	})
	outboxMu.Lock()
	delete(resultsBeforeRestart, msg)
	outboxMu.Unlock()
	restartHelmsman(logger)
}

// waitingResultsInMemory returns the other results that a restart waits for and
// that are only queued in memory. One that is being sent or stored right now is
// left out: storing it as well would only add a copy.
func waitingResultsInMemory(except *ipcpb.ControlMessage) []*ipcpb.ControlMessage {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	var results []*ipcpb.ControlMessage
	for _, queued := range outbox {
		if _, waits := resultsBeforeRestart[queued]; waits && queued != except {
			results = append(results, queued)
		}
	}
	return results
}

// storeBeforeRestart tries to store every result once, all within one limit. A
// store that hangs does not keep it longer, but the durable queue takes one
// store at a time, so it can keep the others from being stored.
func storeBeforeRestart(results []*ipcpb.ControlMessage, store func(*ipcpb.ControlMessage) error, limit time.Duration) []error {
	type outcome struct {
		index int
		err   error
	}
	outcomes := make(chan outcome, len(results))
	errs := make([]error, len(results))
	for i, result := range results {
		errs[i] = errors.New("storing it took too long")
		clone := proto.CloneOf(result)
		go func() { outcomes <- outcome{i, store(clone)} }()
	}
	end := time.After(limit)
	for range results {
		select {
		case done := <-outcomes:
			errs[done.index] = done.err
		case <-end:
			return errs
		}
	}
	return errs
}

// logWithoutWaiting writes log lines that a restart or an exit must not wait
// for: blocked log output blocks whoever logs. The lines can be lost.
func logWithoutWaiting(logger logging.Logger, write func()) {
	if logger != nil {
		go write()
	}
}

func restartWaitsFor(msg *ipcpb.ControlMessage) bool {
	outboxMu.Lock()
	defer outboxMu.Unlock()
	_, waits := resultsBeforeRestart[msg]
	return waits
}

// restartAfterResult restarts Helmsman if that waits for msg, which has been
// sent or stored, or is lost. It does so once in this process, and first tries
// to store the other results that a restart waits for. The caller must not hold
// outboxMu.
func restartAfterResult(msg *ipcpb.ControlMessage) {
	outboxMu.Lock()
	logger, waits := resultsBeforeRestart[msg]
	delete(resultsBeforeRestart, msg)
	outboxMu.Unlock()
	if !waits || !selfRestartClaimed.CompareAndSwap(false, true) {
		return
	}
	others := waitingResultsInMemory(msg)
	if len(others) == 0 {
		restartHelmsman(logger)
		return
	}
	// The caller may be sending other messages, so it does not wait.
	go func(store func(*ipcpb.ControlMessage) error, limit time.Duration, restart func(logging.Logger)) {
		storeBeforeRestart(others, store, limit)
		restart(logger)
	}(storeResultForRestart, restartStoreLimit, restartHelmsman)
}
