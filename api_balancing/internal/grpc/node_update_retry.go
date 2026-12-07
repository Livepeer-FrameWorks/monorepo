package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// retryWaitAfterDeadline is how long after a failed attempt's result deadline
// a retry of an attempt that may have included Mist waits. The deadline is 15
// minutes after the send; Helmsman gives each component 30 minutes and its
// Mist reload steps a few more, so by then that attempt has ended on the node.
// Nothing proves it stopped; the wait is the guard.
const retryWaitAfterDeadline = 20 * time.Minute

// RetryNodeUpdate returns a node's failed edge update to idle with no target
// and the operator's note, so the release reconciler starts the update again.
func (s *FoghornGRPCServer) RetryNodeUpdate(ctx context.Context, req *foghorncontrolpb.RetryNodeUpdateRequest) (*foghorncontrolpb.RetryNodeUpdateResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "only a platform operator may retry an edge update")
	}
	clusterID, nodeID, attemptID := strings.TrimSpace(req.GetClusterId()), strings.TrimSpace(req.GetNodeId()), strings.TrimSpace(req.GetAttemptId())
	if clusterID == "" || nodeID == "" || attemptID == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_id, node_id and attempt_id are required")
	}
	if s.db == nil {
		return nil, status.Error(codes.Unavailable, "database not configured")
	}
	q := foghorndb.New(s.db)
	row, err := q.GetNodeUpdateProgress(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Errorf(codes.NotFound, "node %s has no saved update", nodeID)
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to load the node's update")
	}
	if !s.nodeInCluster(ctx, nodeID, row.ClusterID, clusterID) {
		return nil, status.Errorf(codes.NotFound, "node %s is not an edge of cluster %s", nodeID, clusterID)
	}
	if row.Phase != "failed" {
		return nil, status.Errorf(codes.FailedPrecondition, "node %s update is %s; only a failed update can be retried", nodeID, row.Phase)
	}
	if row.AttemptID != attemptID || row.RowVersion != req.GetRowVersion() {
		return nil, status.Errorf(codes.Aborted, "node %s now has attempt %q at row version %d, not the one named; read its status again",
			nodeID, row.AttemptID, row.RowVersion)
	}
	mayIncludeMist := !row.AttemptIncludesMist.Valid || row.AttemptIncludesMist.Bool
	if mayIncludeMist && row.Deadline.Valid {
		if until := row.Deadline.Time.Add(retryWaitAfterDeadline); time.Now().Before(until) {
			return nil, status.Errorf(codes.FailedPrecondition, "attempt %s may have included Mist and may still run on the node until %s; retry after that",
				attemptID, until.UTC().Format(time.RFC3339))
		}
	}
	saved, err := q.RetryFailedNodeUpdate(ctx, foghorndb.RetryFailedNodeUpdateParams{
		OperatorNote: strings.TrimSpace(req.GetNote()), NodeID: nodeID, AttemptID: attemptID, RowVersion: req.GetRowVersion(),
	})
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to save the retry")
	}
	if saved == 0 {
		return nil, status.Errorf(codes.Aborted, "node %s update changed while it was retried; read its status again", nodeID)
	}
	if s.logger != nil {
		s.logger.WithFields(logging.Fields{
			"node_id": nodeID, "cluster_id": clusterID, "attempt_id": attemptID, "note": req.GetNote(),
		}).Info("Operator retried a failed edge update")
	}
	return &foghorncontrolpb.RetryNodeUpdateResponse{RowVersion: req.GetRowVersion() + 1}, nil
}

// nodeInCluster reports whether the node is an edge of clusterID: by the
// cluster its update saved, or, for an update an older Foghorn saved, by the
// node this Foghorn tracks or Quartermaster's edges of the cluster.
func (s *FoghornGRPCServer) nodeInCluster(ctx context.Context, nodeID, savedCluster, clusterID string) bool {
	if savedCluster != "" {
		return savedCluster == clusterID
	}
	if node := state.DefaultManager().GetNodeState(nodeID); node != nil {
		return node.ClusterID == clusterID
	}
	registered, err := registeredEdgeNodes(ctx, clusterID)
	return err == nil && slices.Contains(registered, nodeID)
}
