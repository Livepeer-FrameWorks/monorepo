package control

import (
	"context"
	"fmt"
	"runtime/debug"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// maxControlHandlers bounds the messages of one control connection being
// handled at once. A node replaying its outbox after an outage stays below it.
const maxControlHandlers = 4096

// controlWork runs the message handlers of one control connection. Edges are
// run by tenants too, so what one connection sends must neither exhaust nor
// end the process the cell's other nodes are connected to.
type controlWork struct {
	ctx    context.Context
	nodeID func() string
	slots  chan struct{}
}

func newControlWork(ctx context.Context, nodeID func() string) *controlWork {
	return &controlWork{ctx: ctx, nodeID: nodeID, slots: make(chan struct{}, maxControlHandlers)}
}

// run handles one message in its own goroutine. At the bound it blocks the
// caller, the connection's receive loop, until a handler returns; work for a
// connection that ended meanwhile is dropped.
func (w *controlWork) run(handler func()) {
	select {
	case w.slots <- struct{}{}:
	case <-w.ctx.Done():
		return
	}
	nodeID := w.nodeID()
	go func() {
		defer func() { <-w.slots }()
		//nolint:errcheck // recoverHandler logged the panic; there is nothing to answer
		_ = recoverHandler(nodeID, func() error { handler(); return nil })
	}()
}

// recoverHandler returns a panic of a message handler as its error.
func recoverHandler(nodeID string, handler func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("control message handler panicked: %v", cause)
			controlLogger().WithFields(logging.Fields{
				"node_id": nodeID, "panic": fmt.Sprint(cause), "stack": string(debug.Stack()),
			}).Error("Control message handler panicked")
		}
	}()
	return handler()
}
