package control

import (
	"testing"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// announcedStream is a connection whose Foghorn opened it with
// ControlCapabilities naming connectionID.
func announcedStream(connectionID string) *streamConn {
	connection := newStreamConn(nil, "node-1")
	connection.updates.observe(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ControlCapabilities{
		ControlCapabilities: &ipcpb.ControlCapabilities{DurableDeliveryAcks: true, UpdateConnectionId: connectionID},
	}})
	return connection
}

func updateMessage(requestID, connectionID string) *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{RequestId: requestID, Payload: &ipcpb.ControlMessage_DesiredStateUpdate{DesiredStateUpdate: &ipcpb.DesiredStateUpdate{
		NodeId: "node-1", TargetRelease: "stable:v2", ConnectionId: connectionID,
		Components: []*ipcpb.DesiredComponent{{Component: "helmsman", Version: "v2"}},
	}}}
}

// An update that names an earlier stream of this Helmsman is refused: it was
// meant for a connection that has ended, for example relayed and delayed.
func TestUpdateForAnEarlierStreamIsRefused(t *testing.T) {
	connection := announcedStream("stream-2")
	if reason := desiredStateUpdateRefusal(connection, updateMessage("attempt-1", "stream-1")); reason == "" {
		t.Fatal("an update for an earlier stream was accepted")
	}
	if reason := desiredStateUpdateRefusal(connection, updateMessage("attempt-1", "stream-2")); reason != "" {
		t.Fatalf("an update for this stream was refused: %s", reason)
	}
}

// Once Foghorn announces update connection IDs on a stream, every update on it
// needs an attempt ID and the stream's ID.
func TestUpdateWithoutAnIDIsRefusedWhenFoghornAnnouncesIDs(t *testing.T) {
	connection := announcedStream("stream-2")
	for name, msg := range map[string]*ipcpb.ControlMessage{
		"no attempt ID":    updateMessage("", "stream-2"),
		"no connection ID": updateMessage("attempt-1", ""),
	} {
		if reason := desiredStateUpdateRefusal(connection, msg); reason == "" {
			t.Errorf("%s: the update was accepted", name)
		}
	}
}

// An older Foghorn announces no ID and may relay updates without one; its
// updates run as before.
func TestUpdatesFromAnOlderFoghornAreNotChecked(t *testing.T) {
	for name, connection := range map[string]*streamConn{
		"capabilities without an ID": announcedStream(""),
		"no capabilities":            newStreamConn(nil, "node-1"),
		"connection built in a test": {},
	} {
		if reason := desiredStateUpdateRefusal(connection, updateMessage("", "")); reason != "" {
			t.Errorf("%s: refused: %s", name, reason)
		}
	}
	// The stream's first message decides; a later one changes nothing.
	connection := newStreamConn(nil, "node-1")
	connection.updates.observe(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_Heartbeat{Heartbeat: &ipcpb.Heartbeat{}}})
	connection.updates.observe(&ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ControlCapabilities{
		ControlCapabilities: &ipcpb.ControlCapabilities{UpdateConnectionId: "late"},
	}})
	if reason := desiredStateUpdateRefusal(connection, updateMessage("", "")); reason != "" {
		t.Errorf("a capabilities message after the first message changed the checks: %s", reason)
	}
}

// A copy of the connection with a canonical node ID keeps the announcement.
func TestUpdateAnnouncementSurvivesTheNodeIDChange(t *testing.T) {
	connection := announcedStream("stream-2")
	publishConn(connection)
	t.Cleanup(clearConn)
	updateConnNodeID(connection, "canonical-node")
	if reason := desiredStateUpdateRefusal(getConnection(), updateMessage("", "stream-2")); reason == "" {
		t.Fatal("the copy with the canonical node ID lost the stream's announcement")
	}
}
