package jobs

import (
	"context"
	"database/sql"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// recordingNodeMembership is a seam over control.NodeClusterMembership.
var recordingNodeMembership = control.NodeClusterMembership

// settleAwaitedSegments records as lost the recording's segments that have not
// reached storage once there is proof they never will: the recording's
// retention ended, or its recording node left the cluster. A node that is
// offline but still a member keeps its disk and can still offer or report its
// segments, however long it stays away, so it settles nothing; neither does a
// membership lookup that fails. It reports whether any segment was recorded
// lost.
func settleAwaitedSegments(ctx context.Context, logger logging.Logger, dvrHash, recordingNode string, retentionUntil sql.NullTime) (bool, error) {
	reason := ""
	switch {
	case retentionUntil.Valid && !time.Now().Before(retentionUntil.Time):
		reason = control.DVRSegmentDropRetentionExpired
	case recordingNode != "" && !nodeAlive(recordingNode) &&
		recordingNodeMembership(ctx, recordingNode) == control.NodeMembershipRemoved:
		reason = control.DVRSegmentDropNodeRemoved
	default:
		return false, nil
	}
	lost, err := control.MarkAwaitedDVRSegmentsLost(ctx, dvrHash, reason)
	if err != nil {
		return false, err
	}
	if lost > 0 {
		logger.WithFields(logging.Fields{
			"dvr_hash":       dvrHash,
			"recording_node": recordingNode,
			"reason":         reason,
			"segments_lost":  lost,
		}).Warn("DVR segments that never reached storage can no longer arrive; recorded as lost")
	}
	return lost > 0, nil
}
