package control

import (
	"sync"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// finishedUpdateAttempts is how many finished attempts are remembered.
const finishedUpdateAttempts = 32

// updateAttempt is one attempt of Foghorn to update this node. result is set
// before done is closed, and does not change afterwards.
type updateAttempt struct {
	done   chan struct{}
	result *ipcpb.UpdateApplyResult
}

// updateAttemptLog remembers the attempts of this process by id: every one that
// runs or waits, and the last finished ones.
type updateAttemptLog struct {
	mu       sync.Mutex
	byID     map[string]*updateAttempt
	finished []string
}

var updateAttempts updateAttemptLog

// begin returns the attempt with this id, and whether it is new, so that the
// caller has to run and finish it. An empty id always starts a new attempt.
func (l *updateAttemptLog) begin(id string) (attempt *updateAttempt, first bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if known := l.byID[id]; id != "" && known != nil {
		return known, false
	}
	attempt = &updateAttempt{done: make(chan struct{})}
	if id != "" {
		if l.byID == nil {
			l.byID = make(map[string]*updateAttempt)
		}
		l.byID[id] = attempt
	}
	return attempt, true
}

// finish records the result and gives it to everyone who waits for it.
func (l *updateAttemptLog) finish(id string, attempt *updateAttempt, result *ipcpb.UpdateApplyResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	attempt.result = result
	close(attempt.done)
	if id == "" {
		return
	}
	l.finished = append(l.finished, id)
	if len(l.finished) > finishedUpdateAttempts {
		delete(l.byID, l.finished[0])
		l.finished = l.finished[1:]
	}
}
