package federation

import (
	"context"
	"sync"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
)

// peerFrameKey names the state a federation frame describes. Two frames with one key are two versions of it.
type peerFrameKey struct {
	kind     string
	tenantID string
	name     string
	nodeID   string
}

func peerFrameKeyOf(msg *foghornfederationpb.PeerMessage) peerFrameKey {
	switch payload := msg.GetPayload().(type) {
	case *foghornfederationpb.PeerMessage_StreamAd:
		return peerFrameKey{kind: "stream", tenantID: payload.StreamAd.GetTenantId(), name: payload.StreamAd.GetInternalName()}
	case *foghornfederationpb.PeerMessage_StreamLifecycle:
		return peerFrameKey{kind: "lifecycle", tenantID: payload.StreamLifecycle.GetTenantId(), name: payload.StreamLifecycle.GetInternalName()}
	case *foghornfederationpb.PeerMessage_ReplicationEvent:
		return peerFrameKey{kind: "replication", name: payload.ReplicationEvent.GetStreamName(), nodeID: payload.ReplicationEvent.GetClusterId() + "/" + payload.ReplicationEvent.GetNodeId()}
	case *foghornfederationpb.PeerMessage_ArtifactAd:
		return peerFrameKey{kind: "artifacts"}
	default:
		return peerFrameKey{}
	}
}

// supersedesPeerFrame reports whether next replaces a queued frame with the same key. Producers run concurrently, so
// a frame built earlier can be queued later: the publisher's order decides, and at one revision the end of a stream
// wins over its live state, as it does at the receiver.
func supersedesPeerFrame(queued, next *foghornfederationpb.PeerMessage) bool {
	if before, after := queued.GetStreamLifecycle(), next.GetStreamLifecycle(); before != nil && after != nil {
		if before.GetSourceRevision() != after.GetSourceRevision() {
			return after.GetSourceRevision() > before.GetSourceRevision()
		}
		return before.GetIsLive() || !after.GetIsLive()
	}
	if before, after := queued.GetStreamAd(), next.GetStreamAd(); before != nil && after != nil {
		if a, b := before.GetSourceLeaseEpoch(), after.GetSourceLeaseEpoch(); a > 0 && b > 0 && a != b {
			return b > a
		}
		if a, b := before.GetSourceRevision(), after.GetSourceRevision(); a > 0 && b > 0 {
			if a != b {
				return b > a
			}
			if before.GetSourceActive() != after.GetSourceActive() {
				return before.GetSourceActive()
			}
		}
		return after.GetTimestamp() >= before.GetTimestamp()
	}
	return true
}

// peerMailbox holds the frames one peer has not been sent yet: the newest state per key, in the order the keys were
// first queued. Its size is bounded by the streams it describes, not by how often they are refreshed, so a slow peer
// receives current state and never loses a stream to another one's refresh. put never blocks.
type peerMailbox struct {
	mu     sync.Mutex
	order  []peerFrameKey
	frames map[peerFrameKey]*foghornfederationpb.PeerMessage
	ready  chan struct{}
}

func newPeerMailbox() *peerMailbox {
	return &peerMailbox{frames: make(map[peerFrameKey]*foghornfederationpb.PeerMessage), ready: make(chan struct{}, 1)}
}

func (m *peerMailbox) put(msg *foghornfederationpb.PeerMessage) {
	key := peerFrameKeyOf(msg)
	m.mu.Lock()
	queued, found := m.frames[key]
	if !found {
		m.order = append(m.order, key)
	}
	if !found || supersedesPeerFrame(queued, msg) {
		m.frames[key] = msg
	}
	m.mu.Unlock()
	select {
	case m.ready <- struct{}{}:
	default:
	}
}

// take returns the frame that waited longest, or nil when there is none.
func (m *peerMailbox) take() *foghornfederationpb.PeerMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) == 0 {
		return nil
	}
	key := m.order[0]
	m.order = m.order[1:]
	msg := m.frames[key]
	delete(m.frames, key)
	return msg
}

// next waits for a frame and returns nil when ctx ends. It has a single caller, the peer's writer.
func (m *peerMailbox) next(ctx context.Context) *foghornfederationpb.PeerMessage {
	for {
		if ctx.Err() != nil {
			return nil
		}
		if msg := m.take(); msg != nil {
			return msg
		}
		select {
		case <-ctx.Done():
			return nil
		case <-m.ready:
		}
	}
}

// keepRemovals drops every frame but the ends of streams. Live state is sent anew when the peer reconnects; an end
// is announced once, and the peer would refuse a new publisher until its own record of the stream expired.
func (m *peerMailbox) keepRemovals() {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.order[:0:0]
	for _, key := range m.order {
		if ended := m.frames[key].GetStreamLifecycle(); ended != nil && !ended.GetIsLive() {
			kept = append(kept, key)
			continue
		}
		delete(m.frames, key)
	}
	m.order = kept
}

// retainTenants drops the frames of tenants the peer no longer carries.
func (m *peerMailbox) retainTenants(carries func(tenantID string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.order[:0:0]
	for _, key := range m.order {
		if carries(key.tenantID) {
			kept = append(kept, key)
			continue
		}
		delete(m.frames, key)
	}
	m.order = kept
}
