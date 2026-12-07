package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/state"

	foghornrelaypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_relay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

func desiredUpdate(components ...string) *ipcpb.DesiredStateUpdate {
	update := &ipcpb.DesiredStateUpdate{NodeId: "node-1", TargetRelease: "stable:v1.2.3"}
	for _, component := range components {
		update.Components = append(update.Components, &ipcpb.DesiredComponent{Component: component, Version: "v1.2.3"})
	}
	return update
}

func installConn(nodeID string, c *conn) {
	registry.mu.Lock()
	registry.conns[nodeID] = c
	registry.mu.Unlock()
}

func TestMistUpdateNeedsConnectionThatReportsRequestLogin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		login   bool
		update  *ipcpb.DesiredStateUpdate
		wantErr error
	}{
		{"mist without the capability", false, desiredUpdate("mist"), ErrMistRequestLoginMissing},
		{"mist name Helmsman trims", false, desiredUpdate(" mist "), ErrMistRequestLoginMissing},
		{"mist next to another component", false, desiredUpdate("helmsman", "mist"), ErrMistRequestLoginMissing},
		{"helmsman without the capability", false, desiredUpdate("helmsman"), nil},
		{"caddy without the capability", false, desiredUpdate("caddy"), nil},
		{"mist with the capability", true, desiredUpdate("mist"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ensureRegistry(t)
			setCommandRelay(t, nil)
			stream := &fakeControlStream{}
			installConn("node-1", &conn{stream: stream, release: make(chan struct{}), mistRequestLogin: tc.login})

			err := SendLocalDesiredStateUpdate("node-1", "", tc.update)
			if tc.wantErr == nil {
				if err != nil || len(stream.sent) != 1 {
					t.Fatalf("err=%v sent=%d, want one delivered update", err, len(stream.sent))
				}
				return
			}
			if !errors.Is(err, ErrMistUpdateHeld) || !errors.Is(err, tc.wantErr) || len(stream.sent) != 0 {
				t.Fatalf("err=%v sent=%d, want a hold for %v and nothing sent", err, len(stream.sent), tc.wantErr)
			}
		})
	}
}

func TestMistUpdateRefusedAfterReconnectToOldHelmsman(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)
	newStream, oldStream := &fakeControlStream{}, &fakeControlStream{}
	newHelmsman := &conn{stream: newStream, fence: 1, release: make(chan struct{}), mistRequestLogin: true}
	oldHelmsman := &conn{stream: oldStream, fence: 2, release: make(chan struct{})}
	installConn("node-1", newHelmsman)
	if err := MistUpdateHold("node-1"); err != nil {
		t.Fatalf("a capable connection was held: %v", err)
	}

	installConn("node-1", oldHelmsman)
	retireConn(newHelmsman)
	if err := SendDesiredStateUpdate("node-1", "", desiredUpdate("mist")); !errors.Is(err, ErrMistRequestLoginMissing) {
		t.Errorf("send after the reconnect = %v, want ErrMistRequestLoginMissing", err)
	}
	if len(newStream.sent)+len(oldStream.sent) != 0 {
		t.Fatalf("MistServer update sent: first connection=%d current connection=%d", len(newStream.sent), len(oldStream.sent))
	}
}

// The sender has already picked the capable connection and waits for its send
// gate while a reconnect replaces that connection.
func TestMistUpdateRefusedWhenConnectionIsReplacedDuringSend(t *testing.T) {
	ensureRegistry(t)
	setCommandRelay(t, nil)
	newStream, oldStream := &fakeControlStream{}, &fakeControlStream{}
	newHelmsman := &conn{stream: newStream, fence: 1, release: make(chan struct{}), mistRequestLogin: true}
	installConn("node-1", newHelmsman)

	newHelmsman.sendGate.Lock()
	sent := make(chan error, 1)
	go func() { sent <- SendDesiredStateUpdate("node-1", "", desiredUpdate("mist")) }()
	time.Sleep(50 * time.Millisecond)
	installConn("node-1", &conn{stream: oldStream, fence: 2, release: make(chan struct{})})
	retireConn(newHelmsman)
	newHelmsman.sendGate.Unlock()

	if err := <-sent; !errors.Is(err, ErrMistUpdateHeld) {
		t.Errorf("send across the reconnect = %v, want ErrMistUpdateHeld", err)
	}
	if len(newStream.sent)+len(oldStream.sent) != 0 {
		t.Fatalf("MistServer update sent: replaced connection=%d current connection=%d", len(newStream.sent), len(oldStream.sent))
	}
}

// Shared ownership can move to another replica while this one still holds the
// old stream, whose capability then says nothing about the node.
func TestMistUpdateNeedsConfirmedConnectionOwnership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		own     func(context.Context, *state.RedisStateStore) error
		confirm bool
	}{
		{"this connection owns the node", func(ctx context.Context, s *state.RedisStateStore) error {
			_, err := s.AcquireConnOwnerFenced(ctx, "node-1", "self", "10.0.0.1:9090", 1)
			return err
		}, true},
		{"another replica owns the node", func(ctx context.Context, s *state.RedisStateStore) error {
			_, err := s.AcquireConnOwnerFenced(ctx, "node-1", "peer", "10.0.0.2:9090", 2)
			return err
		}, false},
		{"no owner recorded", func(context.Context, *state.RedisStateStore) error { return nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ensureRegistry(t)
			store, _ := newTestStore(t)
			relay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true}}
			setCommandRelay(t, buildRelay(t, store, "self", "10.0.0.1:9090", &mockRelayPool{client: &mockRelayClient{relay: relay}}))
			if err := tc.own(context.Background(), store); err != nil {
				t.Fatal(err)
			}
			stream := &fakeControlStream{}
			installConn("node-1", &conn{stream: stream, fence: 1, release: make(chan struct{}), mistRequestLogin: true})

			err := SendDesiredStateUpdate("node-1", "", desiredUpdate("mist"))
			if relay.last != nil {
				t.Error("the MistServer update was relayed")
			}
			if tc.confirm {
				if err != nil || len(stream.sent) != 1 {
					t.Fatalf("err=%v sent=%d, want one delivered update", err, len(stream.sent))
				}
				return
			}
			if !errors.Is(err, ErrMistUpdateHeld) || errors.Is(err, ErrMistRequestLoginMissing) || len(stream.sent) != 0 {
				t.Fatalf("err=%v sent=%d, want an undecided hold and nothing sent", err, len(stream.sent))
			}
		})
	}
}

// A peer on an earlier release sends whatever it is relayed, so a MistServer
// update never leaves the replica that checks the connection.
func TestMistUpdateIsNeverRelayed(t *testing.T) {
	ensureRegistry(t)
	store, _ := newTestStore(t)
	if ok, err := store.AcquireConnOwnerFenced(context.Background(), "node-1", "peer", "10.0.0.2:9090", 1); err != nil || !ok {
		t.Fatalf("AcquireConnOwnerFenced: ok=%v err=%v", ok, err)
	}
	relay := &fakeFoghornRelayClient{resp: &foghornrelaypb.ForwardCommandResponse{Delivered: true}}
	setCommandRelay(t, buildRelay(t, store, "self", "10.0.0.1:9090", &mockRelayPool{client: &mockRelayClient{relay: relay}}))

	if err := SendDesiredStateUpdate("node-1", "", desiredUpdate("helmsman")); err != nil || relay.last == nil {
		t.Fatalf("helmsman update: err=%v relayed=%v, want it relayed", err, relay.last != nil)
	}
	relay.last = nil
	err := SendDesiredStateUpdate("node-1", "", desiredUpdate("mist"))
	if relay.last != nil {
		t.Error("the MistServer update was relayed")
	}
	if !errors.Is(err, ErrMistUpdateHeld) {
		t.Errorf("mist update = %v, want ErrMistUpdateHeld", err)
	}
}

func TestMistUpdateFollowsTheLatestRegistration(t *testing.T) {
	const nodeID = "node-capability"
	stubFingerprintResolves(t, nodeID, "tenant-a")
	prepareLiveControlStreams(t, nodeID, 1, 2)
	register := func(login bool) *ipcpb.Register {
		return &ipcpb.Register{NodeId: nodeID, ControlProtocolVersion: MinControlProtocolVersion, AppliedConfigSeedVersion: 1, MistRequestLogin: login}
	}
	startLiveControlStream(t, register(true), nodeID, 1)
	if err := MistUpdateHold(nodeID); err != nil {
		t.Fatalf("a capable registration was held: %v", err)
	}
	startLiveControlStream(t, register(false), nodeID, 2)
	if err := MistUpdateHold(nodeID); !errors.Is(err, ErrMistRequestLoginMissing) {
		t.Fatalf("hold after an old Helmsman registered = %v, want ErrMistRequestLoginMissing", err)
	}
}
