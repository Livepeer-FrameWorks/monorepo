package control

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"frameworks/api_sidecar/internal/appconfig/appconfigtest"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// firstMessageStream delivers first as Foghorn's first message, or nothing
// until done is closed.
type firstMessageStream struct {
	fakeControlStream
	first *ipcpb.ControlMessage
	done  chan struct{}
}

func (s *firstMessageStream) Recv() (*ipcpb.ControlMessage, error) {
	if s.first != nil {
		return s.first, nil
	}
	<-s.done
	return nil, os.ErrDeadlineExceeded
}

func unusableQueueFolder(t *testing.T) {
	t.Helper()
	resetControlState(t)
	notADirectory := filepath.Join(t.TempDir(), "outbox-file")
	if err := os.WriteFile(notADirectory, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	appconfigtest.Setenv(t, "FRAMEWORKS_CONTROL_OUTBOX_DIR", notADirectory)
}

func registration() *ipcpb.ControlMessage {
	return &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_Register{Register: &ipcpb.Register{NodeId: "node-1"}}}
}

// Helmsman whose result queue folder cannot be prepared still registers with
// a Foghorn that starts no update on such a node, and says so; Foghorn can
// then still reach it for everything else.
func TestRegistersWithAnUnusableQueueFolder(t *testing.T) {
	unusableQueueFolder(t)
	stream := &firstMessageStream{first: &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ControlCapabilities{
		ControlCapabilities: &ipcpb.ControlCapabilities{DurableDeliveryAcks: true, UpdateConnectionId: "stream-1", StartsNoUpdateWithoutResultQueue: true},
	}}}
	connection, err := prepareAndRegisterControlConnection(stream, "node-1", registration())
	if err != nil {
		t.Fatalf("registration failed: %v", err)
	}
	if len(stream.sent) != 1 || !stream.sent[0].GetRegister().GetUpdateResultsUnusable() {
		t.Fatalf("sent %v, want one registration that says the update results cannot be kept", stream.sent)
	}
	if connection.delivery.current() != durableContractAck || connection.updates.announced() != "stream-1" {
		t.Fatal("the first message, read before registration, did not settle the connection's contracts")
	}
}

// With a Foghorn that does not announce it, or says nothing first, Helmsman
// does not register, as before.
func TestUnusableQueueFolderWithAnOlderFoghornDoesNotRegister(t *testing.T) {
	unusableQueueFolder(t)
	older := &firstMessageStream{first: &ipcpb.ControlMessage{Payload: &ipcpb.ControlMessage_ControlCapabilities{
		ControlCapabilities: &ipcpb.ControlCapabilities{DurableDeliveryAcks: true},
	}}}
	if _, err := prepareAndRegisterControlConnection(older, "node-1", registration()); err == nil || len(older.sent) != 0 {
		t.Fatalf("err %v, sent %v; want no registration", err, older.sent)
	}

	prev := firstMessageWait
	firstMessageWait = 20 * time.Millisecond
	t.Cleanup(func() { firstMessageWait = prev })
	silent := &firstMessageStream{done: make(chan struct{})}
	t.Cleanup(func() { close(silent.done) })
	if _, err := prepareAndRegisterControlConnection(silent, "node-1", registration()); err == nil || len(silent.sent) != 0 {
		t.Fatalf("err %v, sent %v; want no registration", err, silent.sent)
	}
}
