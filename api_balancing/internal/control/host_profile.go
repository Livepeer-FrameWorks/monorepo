package control

import (
	"context"
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/edgehostprofile"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	// HostProfileSendEvery spaces the sends to one node. Helmsman reports
	// the revision it received in its next node report, every ten seconds.
	HostProfileSendEvery = 30 * time.Second

	hostProfileSends = struct {
		sync.Mutex
		last map[string]time.Time
	}{last: make(map[string]time.Time)}
)

// HostProfileDue reports whether a node should be sent the desired host
// profile: its Helmsman accepts host profiles and has not reported receiving
// the desired revision. Delivery ends at receipt; whether the edge's helper
// applies it is the node's report, never assumed.
func HostProfileDue(node *state.NodeState) bool {
	if node == nil || !node.HostProfileReported || !node.IsHealthy || node.IsStale {
		return false
	}
	return node.HostProfileStatus.GetDesiredRevision() < edgehostprofile.Revision
}

// SendHostProfile sends the desired host profile to the node and reports
// whether it sent it. It sends only on a connection this replica holds, so
// only the replica that owns the node's connection delivers, and at most
// once every HostProfileSendEvery per node.
func SendHostProfile(nodeID string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return false
	}
	hostProfileSends.Lock()
	if last, ok := hostProfileSends.last[nodeID]; ok && time.Since(last) < HostProfileSendEvery {
		hostProfileSends.Unlock()
		return false
	}
	hostProfileSends.last[nodeID] = time.Now()
	hostProfileSends.Unlock()
	profile := edgehostprofile.Desired()
	msg := &ipcpb.ControlMessage{
		SentAt:  timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_HostProfile{HostProfile: profile},
	}
	if err := sendOnConnBounded(context.Background(), nodeID, c, msg, 5*time.Second); err != nil {
		if registry.log != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).Warn("Host profile not sent")
		}
		return false
	}
	if registry.log != nil {
		registry.log.WithField("node_id", nodeID).WithField("revision", profile.GetRevision()).Info("Sent the host profile to Helmsman")
	}
	return true
}
