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
// retention ended, or the node holding them left the cluster. Each segment is
// judged by its own holder, so a recording that moved nodes settles the
// segments of a removed earlier node while its current node keeps recording.
// A row recorded before segments carried their node may sit on any node that
// held the recording, so it settles only once every one of them is removed. A
// node that is offline but still a member keeps its disk and can still offer
// or report its segments, however long it stays away, so it settles nothing;
// neither does a membership lookup that fails. It reports whether any segment
// was recorded lost.
func settleAwaitedSegments(ctx context.Context, logger logging.Logger, dvrHash string, retentionUntil sql.NullTime) (bool, error) {
	if retentionUntil.Valid && !time.Now().Before(retentionUntil.Time) {
		lost, err := control.MarkAwaitedDVRSegmentsLost(ctx, dvrHash, control.DVRSegmentDropRetentionExpired)
		if err != nil {
			return false, err
		}
		logSettledSegments(logger, dvrHash, "", control.DVRSegmentDropRetentionExpired, lost)
		return lost > 0, nil
	}
	holders, err := control.ListAwaitedDVRSegmentHolders(ctx, dvrHash)
	if err != nil {
		return false, err
	}
	removed := map[string]bool{}
	nodeRemoved := func(nodeID string) bool {
		known, ok := removed[nodeID]
		if !ok {
			known = !nodeAlive(nodeID) && recordingNodeMembership(ctx, nodeID) == control.NodeMembershipRemoved
			removed[nodeID] = known
		}
		return known
	}
	settled := false
	for _, holder := range holders {
		candidates := []string{holder}
		if holder == "" {
			if candidates, err = control.ListDVRRecordingNodeIDs(ctx, dvrHash); err != nil {
				return settled, err
			}
		}
		proven := len(candidates) > 0
		for _, nodeID := range candidates {
			if nodeID == "" || !nodeRemoved(nodeID) {
				proven = false
				break
			}
		}
		if !proven {
			continue
		}
		lost, markErr := control.MarkAwaitedDVRSegmentsLostOnNode(ctx, dvrHash, holder, control.DVRSegmentDropNodeRemoved)
		if markErr != nil {
			return settled, markErr
		}
		logSettledSegments(logger, dvrHash, holder, control.DVRSegmentDropNodeRemoved, lost)
		settled = settled || lost > 0
	}
	return settled, nil
}

func logSettledSegments(logger logging.Logger, dvrHash, nodeID, reason string, lost int64) {
	if lost == 0 {
		return
	}
	logger.WithFields(logging.Fields{
		"dvr_hash":      dvrHash,
		"node_id":       nodeID,
		"reason":        reason,
		"segments_lost": lost,
	}).Warn("DVR segments that never reached storage can no longer arrive; recorded as lost")
}
