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

// A relayed update reaches Helmsman without its request ID, so one with an
// attempt ID is only sent on the connection this replica holds.
func TestUpdateWithAnAttemptIDIsNeverRelayed(t *testing.T) {
	ensureRegistry(t)
	store, _ := newTestStore(t)
	if ok, err := store.AcquireConnOwnerFenced(context.Background(), "node-1", "peer", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}
	relay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true}}
	setCommandRelay(t, buildRelay(t, store, "self", "10.0.0.1:9090", &mockRelayPool{client: &mockRelayClient{relay: relay}}))

	if err := SendDesiredStateUpdate("node-1", "attempt-1", desiredUpdate("helmsman")); !errors.Is(err, ErrNotConnected) || relay.last != nil {
		t.Fatalf("err = %v, relayed = %t, want ErrNotConnected and nothing relayed", err, relay.last != nil)
	}
	if err := SendDesiredStateUpdate("node-1", "", desiredUpdate("helmsman")); err != nil || relay.last == nil {
		t.Fatalf("err = %v, relayed = %t, want an update without an attempt ID relayed", err, relay.last != nil)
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
