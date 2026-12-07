package control

import (
	"sync/atomic"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// updateStream is what Foghorn announced for edge updates on one control
// stream. It is shared by every streamConn value describing that stream.
//
// A Foghorn at update feature level 3 opens each stream with
// ControlCapabilities naming the stream's update connection ID, sends every
// update on it with that ID and an attempt ID, and never relays one. On such a
// stream an update without either, or for another stream, is refused. An older
// Foghorn announces no ID, and its updates run unchecked.
type updateStream struct {
	// connectionID is set from the stream's first message: the announced ID,
	// or empty when that message announced none.
	connectionID atomic.Pointer[string]
}

func newUpdateStream() *updateStream { return &updateStream{} }

// observe settles the announcement from the first message Foghorn sends.
func (s *updateStream) observe(msg *ipcpb.ControlMessage) {
	if s == nil || s.connectionID.Load() != nil {
		return
	}
	announced := msg.GetControlCapabilities().GetUpdateConnectionId()
	s.connectionID.CompareAndSwap(nil, &announced)
}

// announced returns the stream's update connection ID, or empty.
func (s *updateStream) announced() string {
	if s == nil {
		return ""
	}
	if id := s.connectionID.Load(); id != nil {
		return *id
	}
	return ""
}

// desiredStateUpdateRefusal returns why an update received on connection must
// not run, or empty when it may.
func desiredStateUpdateRefusal(connection *streamConn, msg *ipcpb.ControlMessage) string {
	if connection == nil {
		return ""
	}
	announced := connection.updates.announced()
	if announced == "" {
		return ""
	}
	if msg.GetRequestId() == "" {
		return "update without an attempt ID on a stream whose Foghorn sends every update with one"
	}
	if got := msg.GetDesiredStateUpdate().GetConnectionId(); got != announced {
		return "update for another control stream (" + got + ", this stream is " + announced + ")"
	}
	return ""
}
