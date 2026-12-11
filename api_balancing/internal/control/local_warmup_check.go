package control

import (
	"context"
	"errors"
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/noderelay"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	// LocalWarmupCheckRequestEvery spaces the requests to one node. Helmsman
	// reports a check in its next node report, which it sends every ten
	// seconds.
	LocalWarmupCheckRequestEvery = 10 * time.Second

	localWarmupRequests = struct {
		sync.Mutex
		last map[string]time.Time
	}{last: make(map[string]time.Time)}
)

// warmupProbeFailed decides a warm-up whose probe of the node's address
// failed. When this Foghorn may not connect to that address (it is not
// allowed, or the base is plain HTTP, which no node client sends), a Helmsman that
// registered as one that checks its own endpoint decides instead, by a
// passing check of this attempt received after notBefore; Foghorn asks for it
// and never connects to the address. Every other node, and an attempt saved
// without an ID, waits on the refused probe, so the warm-up fails at its
// deadline naming it.
func warmupProbeFailed(node *state.NodeState, attemptID, targetRelease string, notBefore time.Time, probeErr error) (bool, string) {
	refused := errors.Is(probeErr, restream.ErrDialBlocked) || errors.Is(probeErr, noderelay.ErrPlainHTTP)
	if !refused || !node.LocalWarmupCheckReported || attemptID == "" {
		return false, probeErr.Error()
	}
	check := node.LocalWarmupCheck
	if check != nil && localWarmupCheckAnswers(check, attemptID, targetRelease) && node.LocalWarmupCheckAt.After(notBefore) {
		if check.GetReady() {
			return true, ""
		}
		RequestLocalWarmupCheck(node.NodeID, attemptID, targetRelease)
		return false, probeErr.Error() + "; Helmsman's local warmup check failed: " + check.GetDetail()
	}
	RequestLocalWarmupCheck(node.NodeID, attemptID, targetRelease)
	return false, probeErr.Error() + "; Helmsman's local warmup check of this update pending"
}

func localWarmupCheckAnswers(check *ipcpb.LocalWarmupCheck, attemptID, targetRelease string) bool {
	return check.GetRequestId() == attemptID && check.GetTargetRelease() == targetRelease
}

// RequestLocalWarmupCheck asks the node's Helmsman to check its own endpoint
// for attemptID, and reports whether it sent the request. It sends only on a
// connection this replica holds, and at most once every
// LocalWarmupCheckRequestEvery per node.
func RequestLocalWarmupCheck(nodeID, attemptID, targetRelease string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return false
	}
	localWarmupRequests.Lock()
	if last, ok := localWarmupRequests.last[nodeID]; ok && time.Since(last) < LocalWarmupCheckRequestEvery {
		localWarmupRequests.Unlock()
		return false
	}
	localWarmupRequests.last[nodeID] = time.Now()
	localWarmupRequests.Unlock()
	msg := &ipcpb.ControlMessage{
		RequestId: attemptID,
		SentAt:    timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_LocalWarmupCheckRequest{LocalWarmupCheckRequest: &ipcpb.LocalWarmupCheckRequest{
			TargetRelease: targetRelease,
		}},
	}
	if err := sendOnConnBounded(context.Background(), nodeID, c, msg, 5*time.Second); err != nil {
		if registry.log != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).WithField("attempt_id", attemptID).Warn("Local warmup check request not sent")
		}
		return false
	}
	if registry.log != nil {
		registry.log.WithField("node_id", nodeID).WithField("attempt_id", attemptID).Info("Asked Helmsman to check its own endpoint for the update warmup")
	}
	return true
}
