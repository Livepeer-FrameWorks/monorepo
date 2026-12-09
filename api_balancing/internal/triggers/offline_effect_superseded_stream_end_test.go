package triggers

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// STREAM_END and the poller's vanish each enqueue an offline effect for the
// same ended source. When the vanish takes the later revision, the STREAM_END
// effect loses the revision CAS and none of its state legs may run, but its
// stream_end analytics fact is the only one Periscope gets for the session and
// must still reach Decklog. A superseded vanish forwards only an end inferred for a resolved ingest
// session, and with no session store none resolves.
func TestApplyOfflineEffect_SupersededStreamEndStillForwardsAnalytics(t *testing.T) {
	reg := installRegistryForTest(t)
	sm := state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	capture, client := startDecklogCapture(t)
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
	p.decklogClient = client

	const (
		tenant     = "tenant-race"
		internal   = "race-stream"
		node       = "node-race"
		generation = "gen-race"
		streamID   = "11111111-1111-4111-8111-0000000000aa"
	)
	projectSourceForTest(t, reg, internal, node, 7, "trigger-race", generation, 1)
	sm.UpdateNodeStats(internal, node, 1, 1, 0, 0, false)
	// The vanish effect (revision 3) published its inactive projection first.
	if !markSourceInactiveForTest(t, reg, internal, node, generation, 3) {
		t.Fatal("vanish revision was not applied")
	}

	tenantID, sid, reqID := tenant, streamID, "stream-end-request-1"
	streamEnd, err := proto.Marshal(&ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: node, TenantId: &tenantID, StreamId: &sid, RequestId: reqID,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: &ipcpb.StreamEndTrigger{StreamName: "live+" + internal}},
	})
	if err != nil {
		t.Fatalf("marshal STREAM_END: %v", err)
	}
	legs, err := p.ApplyOfflineEffect(context.Background(), control.OfflineEffect{
		TenantID: tenant, InternalName: internal, NodeID: node, SourceGeneration: generation, SourceRevision: 2,
		SetNodeOffline: true, DecklogTrigger: streamEnd,
	})
	if !errors.Is(err, control.ErrOfflineEffectSuperseded) {
		t.Fatalf("ApplyOfflineEffect error = %v, want superseded", err)
	}
	if !legs.DecklogDone || legs.SetNodeOfflineDone {
		t.Fatalf("legs = %+v, want only the Decklog leg done", legs)
	}
	got := capture.received()
	if len(got) != 1 || got[0].GetStreamEnd() == nil || got[0].GetRequestId() != reqID {
		t.Fatalf("Decklog received %d trigger(s) %v, want the superseded STREAM_END once", len(got), got)
	}

	lifecycle, err := proto.Marshal(&ipcpb.MistTrigger{
		TriggerType: "STREAM_LIFECYCLE_UPDATE", NodeId: node, TenantId: &tenantID, StreamId: &sid,
		TriggerPayload: &ipcpb.MistTrigger_StreamLifecycleUpdate{StreamLifecycleUpdate: &ipcpb.StreamLifecycleUpdate{
			TenantId: &tenantID, NodeId: node, InternalName: internal, Status: "offline",
		}},
	})
	if err != nil {
		t.Fatalf("marshal lifecycle: %v", err)
	}
	if _, err := p.ApplyOfflineEffect(context.Background(), control.OfflineEffect{
		TenantID: tenant, InternalName: internal, NodeID: node, SourceGeneration: generation, SourceRevision: 2,
		DecklogTrigger: lifecycle,
	}); !errors.Is(err, control.ErrOfflineEffectSuperseded) {
		t.Fatalf("superseded vanish error = %v, want superseded", err)
	}
	if got := capture.received(); len(got) != 1 {
		t.Fatalf("a superseded vanish was forwarded: Decklog received %d trigger(s)", len(got))
	}
}

// A session Foghorn ends itself (node_lost, placement_claim_lost, ...) gets no Mist STREAM_END, so
// its offline effect carries the end Foghorn infers for it under the session's own end id. That end
// must reach Decklog exactly once and unchanged, also when a newer publisher's source already took
// the stream over and the effect loses the revision CAS: it names the ended session, not the stream's
// current source.
func TestApplyOfflineEffect_PlatformEndedSessionForwardsItsOwnEnd(t *testing.T) {
	reg := installRegistryForTest(t)
	state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	capture, client := startDecklogCapture(t)
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
	p.decklogClient = client

	const (
		tenant   = "tenant-lost"
		internal = "lost-stream"
		lostNode = "node-lost"
		lostGen  = "gen-lost"
		streamID = "11111111-1111-4111-8111-0000000000bb"
	)
	endID := control.SessionEndEventID(lostGen)
	tenantID, sid, nodeID := tenant, streamID, lostNode
	platformEnd, err := proto.Marshal(&ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: lostNode, TenantId: &tenantID, StreamId: &sid, RequestId: endID, EventId: endID,
		TriggerUnixMillis: 5000,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: &ipcpb.StreamEndTrigger{
			StreamName: "live+" + internal, NodeId: &nodeID, StreamId: &sid, TriggerUnixMillis: 5000,
			Inferred: true, EndedReason: control.IngestEndedNodeLost,
		}},
	})
	if err != nil {
		t.Fatalf("marshal platform end: %v", err)
	}
	// A newer publisher on another node already owns the stream at a later revision.
	projectSourceForTest(t, reg, internal, "node-new", 9, "trigger-new", "gen-new", 5)

	legs, err := p.ApplyOfflineEffect(context.Background(), control.OfflineEffect{
		TenantID: tenant, InternalName: internal, NodeID: lostNode, SourceGeneration: lostGen, SourceRevision: 2,
		SetNodeOffline: true, TeardownStream: true, BroadcastOffline: true, DecklogTrigger: platformEnd,
	})
	if !errors.Is(err, control.ErrOfflineEffectSuperseded) {
		t.Fatalf("ApplyOfflineEffect error = %v, want superseded", err)
	}
	if !legs.DecklogDone {
		t.Fatalf("legs = %+v, want the Decklog leg done", legs)
	}
	got := capture.received()
	if len(got) != 1 || got[0].GetStreamEnd() == nil {
		t.Fatalf("Decklog received %d trigger(s) %v, want the lost session's end once", len(got), got)
	}
	if got[0].GetEventId() != endID || got[0].GetRequestId() != endID ||
		got[0].GetStreamEnd().GetEndedReason() != control.IngestEndedNodeLost || !got[0].GetStreamEnd().GetInferred() {
		t.Fatalf("forwarded end = %+v, want the lost session's end id %s and reason node_lost", got[0], endID)
	}
}

// The control layer hands the dispatcher an effect whose state legs a newer active session
// superseded (StateSuperseded) when it still owes the end of a session Foghorn ended itself, such as
// the incumbent a publisher on a new node took over. The dispatcher runs no state leg and forwards
// only that end, which names the ended session.
func TestApplyOfflineEffect_SupersededStateStillForwardsPlatformEnd(t *testing.T) {
	installRegistryForTest(t)
	state.ResetDefaultManagerForTests()
	t.Cleanup(func() { state.ResetDefaultManagerForTests() })
	capture, client := startDecklogCapture(t)
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)
	p.decklogClient = client

	const (
		tenant   = "tenant-takeover"
		internal = "takeover-stream"
		oldNode  = "node-gone"
		oldGen   = "gen-superseded"
		streamID = "11111111-1111-4111-8111-0000000000cc"
	)
	endID := control.SessionEndEventID(oldGen)
	tenantID, sid, nodeID := tenant, streamID, oldNode
	platformEnd, err := proto.Marshal(&ipcpb.MistTrigger{
		TriggerType: "STREAM_END", NodeId: oldNode, TenantId: &tenantID, StreamId: &sid, RequestId: endID, EventId: endID,
		TriggerUnixMillis: 7000,
		TriggerPayload: &ipcpb.MistTrigger_StreamEnd{StreamEnd: &ipcpb.StreamEndTrigger{
			StreamName: "live+" + internal, NodeId: &nodeID, StreamId: &sid, TriggerUnixMillis: 7000,
			Inferred: true, EndedReason: control.IngestEndedSupersededByNewNode,
		}},
	})
	if err != nil {
		t.Fatalf("marshal platform end: %v", err)
	}
	legs, err := p.ApplyOfflineEffect(context.Background(), control.OfflineEffect{
		TenantID: tenant, InternalName: internal, NodeID: oldNode, SourceGeneration: oldGen, SourceRevision: 2,
		StateSuperseded: true, DecklogTrigger: platformEnd,
	})
	if err != nil {
		t.Fatalf("ApplyOfflineEffect error = %v", err)
	}
	if !legs.StateSuperseded || !legs.DecklogDone || legs.SetNodeOfflineDone || legs.BroadcastOfflineDone {
		t.Fatalf("legs = %+v, want superseded state and only the Decklog leg done", legs)
	}
	got := capture.received()
	if len(got) != 1 || got[0].GetEventId() != endID || got[0].GetStreamEnd().GetEndedReason() != control.IngestEndedSupersededByNewNode {
		t.Fatalf("Decklog received %v, want the superseded session's end once", got)
	}

	// An effect that already forwarded the end sends nothing again.
	if _, err := p.ApplyOfflineEffect(context.Background(), control.OfflineEffect{
		TenantID: tenant, InternalName: internal, NodeID: oldNode, SourceGeneration: oldGen, SourceRevision: 2,
		StateSuperseded: true, DecklogTrigger: platformEnd, DecklogDone: true,
	}); err != nil {
		t.Fatalf("ApplyOfflineEffect after forward: %v", err)
	}
	if got := capture.received(); len(got) != 1 {
		t.Fatalf("Decklog received %d trigger(s), want the end forwarded once", len(got))
	}
}
