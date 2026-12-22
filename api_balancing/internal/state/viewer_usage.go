package state

import "time"

// ViewerUsageDoubt names why a node's final viewer report cannot be true.
type ViewerUsageDoubt string

const (
	// ViewerUsageTooLong: longer than the session has existed on this replica.
	ViewerUsageTooLong ViewerUsageDoubt = "duration"
	// ViewerUsageTooFast: more bytes than the node's egress budget could send.
	ViewerUsageTooFast ViewerUsageDoubt = "rate"
)

const (
	viewerUsageTimeTolerance = 5 * time.Minute
	viewerUsageRateTolerance = 2
)

// DoubtViewerUsage compares a node's reported duration and transferred bytes with what
// this replica observed itself. A session or budget it does not know raises no
// doubt.
func (sm *StreamStateManager) DoubtViewerUsage(nodeID, streamName, sessionID string, duration time.Duration, bytes int64, now time.Time) (ViewerUsageDoubt, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for _, id := range sm.viewersByNode[nodeID] {
		viewer := sm.virtualViewers[id]
		if viewer == nil || viewer.StreamName != streamName || !viewer.hasMistSessionID(sessionID) || viewer.ConnectTime.IsZero() {
			continue
		}
		if duration > now.Sub(viewer.ConnectTime)+viewerUsageTimeTolerance {
			return ViewerUsageTooLong, true
		}
		break
	}
	node := sm.nodes[nodeID]
	if node != nil && node.BWLimit > 0 && float64(bytes) > node.BWLimit*(duration.Seconds()+1)*viewerUsageRateTolerance {
		return ViewerUsageTooFast, true
	}
	return "", false
}
