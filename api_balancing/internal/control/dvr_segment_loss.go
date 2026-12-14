package control

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A DVR segment that has not reached storage stays awaited for as long as it
// can still arrive. No amount of waiting proves its bytes are gone, so only
// these settle it as lost: the node holding it reports the file missing or
// evicted (DVRSegmentDropped with was_uploaded=false), that node is removed
// from its cluster, or the recording's retention ends.

// Drop reasons Foghorn records for a segment it settles as lost.
const (
	DVRSegmentDropNodeRemoved      = "node_removed"
	DVRSegmentDropRetentionExpired = "retention_expired"
)

// NodeMembership is whether a node still belongs to its cluster.
type NodeMembership int

const (
	// NodeMembershipUnknown is a failed lookup. It is never proof of removal.
	NodeMembershipUnknown NodeMembership = iota
	// NodeMembershipMember is a registered node that is not retired or
	// evicted, online or not. Its disk may still hold segments.
	NodeMembershipMember
	// NodeMembershipRemoved is a node Quartermaster has retired or evicted,
	// or no longer has. It never returns.
	NodeMembershipRemoved
)

// nodeMembershipTimeout bounds the Quartermaster lookup.
const nodeMembershipTimeout = 5 * time.Second

// NodeClusterMembership asks Quartermaster whether nodeID is still a member of
// its cluster.
func NodeClusterMembership(ctx context.Context, nodeID string) NodeMembership {
	if nodeID == "" || quartermasterClient == nil {
		return NodeMembershipUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, nodeMembershipTimeout)
	defer cancel()
	resp, err := quartermasterClient.GetNode(ctx, nodeID)
	if status.Code(err) == codes.NotFound {
		return NodeMembershipRemoved
	}
	if err != nil {
		return NodeMembershipUnknown
	}
	return nodeMembershipFromStatus(resp.GetNode().GetStatus())
}

func nodeMembershipFromStatus(nodeStatus string) NodeMembership {
	switch nodeStatus {
	case quartermasterpb.NodeStatusRetired, quartermasterpb.NodeStatusEvicted:
		return NodeMembershipRemoved
	default:
		return NodeMembershipMember
	}
}

// IsAwaitedDVRSegment reports whether a ledger row is a segment that has not
// reached storage and may still arrive: pending or failed_upload, or recorded
// lost by FinalizeDVR only because its upload had not finished.
func IsAwaitedDVRSegment(status, dropReason string) bool {
	switch status {
	case "pending", "failed_upload":
		return true
	case "lost_local":
		return dropReason == DVRSegmentDropUploadUnfinished
	default:
		return false
	}
}

// MarkAwaitedDVRSegmentsLost records every awaited segment of the recording as
// lost with reason. The caller holds proof that none of them can arrive.
func MarkAwaitedDVRSegmentsLost(ctx context.Context, artifactHash, reason string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	n, err := foghorndb.New(db).MarkAwaitedDVRSegmentsLost(ctx, foghorndb.MarkAwaitedDVRSegmentsLostParams{
		ArtifactHash: artifactHash, DropReason: reason,
	})
	if err != nil {
		return 0, fmt.Errorf("mark awaited segments lost: %w", err)
	}
	return n, nil
}

// ListAwaitedDVRSegmentHolders returns the nodes holding the recording's
// awaited segments; "" stands for rows recorded before segments carried their
// node.
func ListAwaitedDVRSegmentHolders(ctx context.Context, artifactHash string) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	nodes, err := foghorndb.New(db).ListAwaitedDVRSegmentHolders(ctx, artifactHash)
	if err != nil {
		return nil, fmt.Errorf("list awaited segment holders: %w", err)
	}
	return nodes, nil
}

// ListDVRRecordingNodeIDs returns every node that has held the recording's
// files.
func ListDVRRecordingNodeIDs(ctx context.Context, artifactHash string) ([]string, error) {
	if db == nil {
		return nil, sql.ErrConnDone
	}
	nodes, err := foghorndb.New(db).ListDVRRecordingNodeIDs(ctx, artifactHash)
	if err != nil {
		return nil, fmt.Errorf("list recording nodes: %w", err)
	}
	return nodes, nil
}

// MarkAwaitedDVRSegmentsLostOnNode records as lost with reason the awaited
// segments nodeID holds; an empty nodeID names the rows recorded before
// segments carried their node. The caller holds proof that none of them can
// arrive.
func MarkAwaitedDVRSegmentsLostOnNode(ctx context.Context, artifactHash, nodeID, reason string) (int64, error) {
	if db == nil {
		return 0, sql.ErrConnDone
	}
	n, err := foghorndb.New(db).MarkAwaitedDVRSegmentsLostOnNode(ctx, foghorndb.MarkAwaitedDVRSegmentsLostOnNodeParams{
		ArtifactHash: artifactHash, NodeID: nodeID, DropReason: reason,
	})
	if err != nil {
		return 0, fmt.Errorf("mark awaited segments lost on node: %w", err)
	}
	return n, nil
}
