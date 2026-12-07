package control

import (
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// HelmsmanRestartRequestDelay is how long a Helmsman update's warm-up waits
// for the new Helmsman to connect by itself before Foghorn asks the old
// process to restart. Helmsman restarts within seconds of delivering its
// result, so a process still connected after this did not.
var HelmsmanRestartRequestDelay = 30 * time.Second

// RequestHelmsmanRestart asks the node's Helmsman to restart into version, the
// Helmsman its update installed, and reports whether it sent the request. It
// sends only on a connection this replica holds that was registered before
// warmingSince, when the update's result was saved: that connection belongs
// to the process that installed the update and has not restarted. It waits
// HelmsmanRestartRequestDelay after warmingSince first. Helmsman ignores the
// request unless that process installed version and does not run it yet. A
// request that cannot be sent is logged here; the caller asks again later.
func RequestHelmsmanRestart(nodeID, attemptID, targetRelease, version string, warmingSince time.Time) bool {
	if registry == nil || version == "" || time.Since(warmingSince) < HelmsmanRestartRequestDelay {
		return false
	}
	registry.mu.RLock()
	c := registry.conns[nodeID]
	registry.mu.RUnlock()
	if c == nil || !c.registeredAt.Before(warmingSince) {
		return false
	}
	msg := &ipcpb.ControlMessage{
		RequestId: attemptID,
		SentAt:    timestamppb.Now(),
		Payload: &ipcpb.ControlMessage_HelmsmanRestartRequest{HelmsmanRestartRequest: &ipcpb.HelmsmanRestartRequest{
			HelmsmanVersion: version, TargetRelease: targetRelease,
		}},
	}
	if err := c.stream.Send(msg); err != nil {
		if registry.log != nil {
			registry.log.WithError(err).WithField("node_id", nodeID).WithField("attempt_id", attemptID).WithField("helmsman_version", version).
				Warn("Helmsman restart request not sent")
		}
		return false
	}
	if registry.log != nil {
		registry.log.WithField("node_id", nodeID).WithField("attempt_id", attemptID).WithField("helmsman_version", version).
			Info("Asked Helmsman to restart into its installed update")
	}
	return true
}
