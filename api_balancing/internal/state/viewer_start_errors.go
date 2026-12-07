package state

import "errors"

var (
	// ErrViewerSessionOtherStream means the playback session ID already
	// belongs to a viewer of another stream.
	ErrViewerSessionOtherStream = errors.New("viewer session belongs to another stream")
	// ErrNodeEgressCapacityExhausted means the node has no egress budget left
	// for another viewer.
	ErrNodeEgressCapacityExhausted = errors.New("node egress capacity exhausted")
)
