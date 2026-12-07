package control

import (
	"context"
	"errors"
	"testing"

	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	logrustest "github.com/sirupsen/logrus/hooks/test"
)

// Every update carries its attempt ID as the message's request_id, which
// Helmsman echoes on the result.
func TestUpdatesCarryARequestID(t *testing.T) {
	for _, component := range []string{"mist", "helmsman"} {
		t.Run(component, func(t *testing.T) {
			ensureRegistry(t)
			stream := &fakeControlStream{}
			installConn("node-1", &conn{stream: stream, release: make(chan struct{}), mistRequestLogin: true})
			if err := SendDesiredStateUpdate("node-1", "attempt-1", desiredUpdate(component)); err != nil {
				t.Fatal(err)
			}
			if len(stream.sent) != 1 || stream.sent[0].GetRequestId() != "attempt-1" {
				t.Fatalf("sent %v, want one update with request_id attempt-1", stream.sent)
			}
		})
	}
}

// An update is only sent on the connection this replica holds; a relayed one
// could arrive after a newer one. With or without an attempt ID, nothing is
// relayed.
func TestUpdatesAreNeverRelayed(t *testing.T) {
	ensureRegistry(t)
	store, _ := newTestStore(t)
	if ok, err := store.AcquireConnOwnerFenced(context.Background(), "node-1", "peer", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}
	relay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true}}
	setCommandRelay(t, buildRelay(t, store, "self", "10.0.0.1:9090", &mockRelayPool{client: &mockRelayClient{relay: relay}}))

	for _, attemptID := range []string{"attempt-1", ""} {
		if err := SendDesiredStateUpdate("node-1", attemptID, desiredUpdate("helmsman")); !errors.Is(err, ErrNotConnected) || relay.last != nil {
			t.Fatalf("attempt %q: err = %v, relayed = %t, want ErrNotConnected and nothing relayed", attemptID, err, relay.last != nil)
		}
	}
}

// Every update names the stream it is sent on, the ID that stream announced
// in ControlCapabilities, and the caller's update is left as it was.
func TestUpdateCarriesItsConnectionID(t *testing.T) {
	for _, component := range []string{"mist", "helmsman"} {
		t.Run(component, func(t *testing.T) {
			ensureRegistry(t)
			stream := &fakeControlStream{}
			installConn("node-1", &conn{stream: stream, release: make(chan struct{}), mistRequestLogin: true, updateConnectionID: "stream-7"})
			update := desiredUpdate(component)
			if err := SendDesiredStateUpdate("node-1", "attempt-1", update); err != nil {
				t.Fatal(err)
			}
			if len(stream.sent) != 1 || stream.sent[0].GetDesiredStateUpdate().GetConnectionId() != "stream-7" {
				t.Fatalf("sent %v, want one update with connection_id stream-7", stream.sent)
			}
			if update.GetConnectionId() != "" {
				t.Fatalf("the caller's update was changed: %v", update)
			}
		})
	}
}

// Each control stream announces its own update connection ID first.
func TestEachStreamAnnouncesItsOwnConnectionID(t *testing.T) {
	first, second := &fakeControlStream{}, &fakeControlStream{}
	firstID, err := announceControlCapabilities(first)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := announceControlCapabilities(second)
	if err != nil {
		t.Fatal(err)
	}
	for i, announced := range []struct {
		stream *fakeControlStream
		id     string
	}{{first, firstID}, {second, secondID}} {
		caps := announced.stream.sent[0].GetControlCapabilities()
		if len(announced.stream.sent) != 1 || !caps.GetDurableDeliveryAcks() || caps.GetUpdateConnectionId() == "" || caps.GetUpdateConnectionId() != announced.id {
			t.Fatalf("stream %d announced %v, want acks and the returned ID %q", i, announced.stream.sent, announced.id)
		}
		if !caps.GetStartsNoUpdateWithoutResultQueue() {
			t.Fatalf("stream %d did not announce that it starts no update without a result queue", i)
		}
	}
	if firstID == secondID {
		t.Fatalf("two streams announced the same ID %q", firstID)
	}
}

// Only a connection that registered without a usable result queue counts.
func TestNodeUpdateResultsUnusable(t *testing.T) {
	ensureRegistry(t)
	if NodeUpdateResultsUnusable("node-1") {
		t.Fatal("a node without a connection here counts as without a result queue")
	}
	installConn("node-1", &conn{stream: &fakeControlStream{}, release: make(chan struct{})})
	installConn("node-2", &conn{stream: &fakeControlStream{}, release: make(chan struct{}), updateResultsUnusable: true})
	if NodeUpdateResultsUnusable("node-1") || !NodeUpdateResultsUnusable("node-2") {
		t.Fatal("the connection's registration was not followed")
	}
}

func TestNodeConnectedHere(t *testing.T) {
	ensureRegistry(t)
	if NodeConnectedHere("node-1") {
		t.Fatal("a node without a connection on this replica counts as connected here")
	}
	installConn("node-1", &conn{stream: &fakeControlStream{}, release: make(chan struct{})})
	if !NodeConnectedHere("node-1") {
		t.Fatal("a node with a connection on this replica does not count as connected here")
	}
}

// The update send log names the attempt.
func TestUpdateSendLogNamesTheAttempt(t *testing.T) {
	ensureRegistry(t)
	stream := &fakeControlStream{}
	installConn("node-1", &conn{stream: stream, release: make(chan struct{})})
	hook := captureRegistryLog(t)
	if err := SendLocalDesiredStateUpdate("node-1", "attempt-7", desiredUpdate("caddy")); err != nil {
		t.Fatal(err)
	}
	for _, entry := range hook.AllEntries() {
		if entry.Message == updateSendLogMessage {
			if got := entry.Data["attempt_id"]; got != "attempt-7" {
				t.Fatalf("attempt_id = %v, want attempt-7", got)
			}
			return
		}
	}
	t.Fatal("no update send log line")
}

func captureRegistryLog(t *testing.T) *logrustest.Hook {
	t.Helper()
	logger, hook := logrustest.NewNullLogger()
	registry.log = logger
	return hook
}
