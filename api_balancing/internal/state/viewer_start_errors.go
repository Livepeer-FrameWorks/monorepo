package state

import "errors"

var (
	// ErrViewerSessionOtherStream means neither the playback session ID nor
	// its per-stream form is free for this stream.
	ErrViewerSessionOtherStream = errors.New("viewer session belongs to another stream")
	// ErrNodeEgressCapacityExhausted means the node has no egress budget left
	// for another viewer.
	ErrNodeEgressCapacityExhausted = errors.New("node egress capacity exhausted")
	// ErrNodeNotConnected means this replica removed the node after it stayed
	// disconnected and has not seen it take a new control connection yet.
	ErrNodeNotConnected = errors.New("node is not connected")
)
