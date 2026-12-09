package control

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"frameworks/api_balancing/internal/state"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	// MistPackageProofRequestDelay is how long a Mist warm-up waits for the
	// check Helmsman makes right after the install, which its next node
	// report carries, before it asks for one.
	MistPackageProofRequestDelay = 20 * time.Second
	// MistPackageProofRequestEvery spaces the requests to one node.
	MistPackageProofRequestEvery = 20 * time.Second

	mistProofRequests = struct {
		sync.Mutex
		last map[string]time.Time
	}{last: make(map[string]time.Time)}
)

// mistPackageProofPasses decides a Mist warm-up by the node's check of the
// package its update installed. A node whose Helmsman does not report checks
// keeps the warm-up as it was. The check must answer this attempt: Helmsman
// makes one with the attempt ID right after the install, and on request. A
// package without a file list (MistServer releases before it) passes as
// before; any other state than verified fails the warm-up.
func mistPackageProofPasses(nodeID, attemptID, version string) (bool, string, error) {
	node := state.DefaultManager().GetNodeState(nodeID)
	if node == nil {
		return false, "node state missing", nil
	}
	if !node.MistPackageProofReported {
		return true, "", nil
	}
	proof := node.MistPackageProof
	if proof == nil || !mistPackageProofAnswers(proof, attemptID, version) {
		return false, "MistServer package proof of this update pending", nil
	}
	switch proof.GetState() {
	case "verified", "no_list":
		return true, "", nil
	}
	return false, "", fmt.Errorf("MistServer package proof %s: %d of %d listed files failed: %s",
		proof.GetState(), proof.GetFilesFailed(), proof.GetFilesChecked(), strings.Join(proof.GetFailures(), "; "))
}

// mistPackageProofAnswers reports whether proof is a check made for the
// attempt. An attempt an older replica started has no ID; the installed
// version then decides.
func mistPackageProofAnswers(proof *ipcpb.MistPackageProof, attemptID, version string) bool {
	if attemptID != "" {
		return proof.GetRequestId() == attemptID
	}
	return version != "" && proof.GetVersion() == version
}

// RequestMistPackageProof asks the node's Helmsman to check its installed
// MistServer for attemptID, and reports whether it sent the request. It sends
// only on a connection this replica holds, only MistPackageProofRequestDelay
// after warmingSince, and at most once every MistPackageProofRequestEvery per
// node. A Helmsman that predates the request ignores it.
func RequestMistPackageProof(nodeID, attemptID string, warmingSince time.Time) bool {
	if registry == nil || time.Since(warmingSince) < MistPackageProofRequestDelay {
		return false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil {
		return false
	}
	mistProofRequests.Lock()
	if last, ok := mistProofRequests.last[nodeID]; ok && time.Since(last) < MistPackageProofRequestEvery {
		mistProofRequests.Unlock()
		return false
	}
	mistProofRequests.last[nodeID] = time.Now()
	mistProofRequests.Unlock()
	msg := &ipcpb.ControlMessage{
		RequestId: attemptID,
		SentAt:    timestamppb.Now(),
		Payload:   &ipcpb.ControlMessage_MistPackageProofRequest{MistPackageProofRequest: &ipcpb.MistPackageProofRequest{}},
	}
	if err := sendOnConnBounded(context.Background(), nodeID, c, msg, 5*time.Second); err != nil {
		if registry.log != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).WithField("attempt_id", attemptID).Warn("MistServer package proof request not sent")
		}
		return false
	}
	if registry.log != nil {
		registry.log.WithField("node_id", nodeID).WithField("attempt_id", attemptID).Info("Asked Helmsman to check the installed MistServer package")
	}
	return true
}
