package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	foghorncontrolpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_control"
	"github.com/spf13/cobra"
)

// edgeRetrier reads a cluster's edge update states and retries one.
type edgeRetrier interface {
	NodeStatuses(ctx context.Context, clusterID string) ([]*foghorncontrolpb.NodeUpdateStatus, error)
	RetryNodeUpdate(ctx context.Context, req *foghorncontrolpb.RetryNodeUpdateRequest) (*foghorncontrolpb.RetryNodeUpdateResponse, error)
}

// runEdgeRolloutRetry retries the failed update of one edge: it names the
// attempt and row version the edge reports now, so Foghorn reopens exactly
// that attempt and refuses if anything changed since.
func runEdgeRolloutRetry(ctx context.Context, w io.Writer, src edgeRetrier, clusterID, nodeID, note string) error {
	statuses, err := src.NodeStatuses(ctx, clusterID)
	if err != nil {
		return fmt.Errorf("read node update state from Foghorn: %w", err)
	}
	var status *foghorncontrolpb.NodeUpdateStatus
	for _, candidate := range statuses {
		if candidate.GetNodeId() == nodeID {
			status = candidate
		}
	}
	switch {
	case status == nil:
		return fmt.Errorf("edge %s is not reported by cluster %s's Foghorn", nodeID, clusterID)
	case status.GetPhase() != "failed":
		return fmt.Errorf("edge %s update is not failed (phase %q); only a failed update can be retried", nodeID, status.GetPhase())
	case status.GetAttempt() == nil:
		return fmt.Errorf("edge %s: its Foghorn is from before v0.3.18 and cannot retry an update", nodeID)
	case status.GetAttempt().GetAttemptId() == "":
		return fmt.Errorf("edge %s: its failed update has no attempt ID (sent by an older Foghorn or relayed); change the release target instead", nodeID)
	}
	attempt := status.GetAttempt()
	if _, err := src.RetryNodeUpdate(ctx, &foghorncontrolpb.RetryNodeUpdateRequest{
		ClusterId: clusterID, NodeId: nodeID, AttemptId: attempt.GetAttemptId(), RowVersion: attempt.GetRowVersion(), Note: note,
	}); err != nil {
		return fmt.Errorf("retry edge %s attempt %s: %w", nodeID, attempt.GetAttemptId(), err)
	}
	_, _ = fmt.Fprintf(w, "%s: attempt %s returned to idle; the release reconciler starts the update again on its next pass\n", nodeID, attempt.GetAttemptId())
	return nil
}

// liveEdgeRetrier reads and retries through one cluster's Foghorn.
type liveEdgeRetrier struct {
	*liveEdgeRolloutSource
	clusterID string
}

// RetryNodeUpdate uses the Foghorn connection the status read opened.
func (r liveEdgeRetrier) RetryNodeUpdate(ctx context.Context, req *foghorncontrolpb.RetryNodeUpdateRequest) (*foghorncontrolpb.RetryNodeUpdateResponse, error) {
	fh, ok := r.foghorns[r.clusterID]
	if !ok {
		return nil, fmt.Errorf("no Foghorn connection for cluster %s", r.clusterID)
	}
	cctx, cancel := clusterNodesRPCContext(ctx, r.fhCtx, edgeRolloutRPCTimeout)
	defer cancel()
	return fh.RetryNodeUpdate(cctx, req)
}

func newClusterEdgesRolloutRetryCmd() *cobra.Command {
	var clusterID, nodeID, note string
	cmd := &cobra.Command{
		Use:   "retry",
		Short: "Retry an edge's failed release update",
		Long: `Return one edge's failed release update to idle, so the release reconciler
starts it again on its next pass. The retry names the failed attempt and the
version of its saved state that rollout status reads now; Foghorn refuses it
when anything changed since, while the update is not failed, and, for an
attempt that may have included Mist, until Helmsman's own limit for that
attempt has passed.`,
		Example: `  frameworks cluster edges rollout retry --cluster-id media-eu --node edge-1 --note "checked the edge"`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			clusterID, nodeID = strings.TrimSpace(clusterID), strings.TrimSpace(nodeID)
			if clusterID == "" || nodeID == "" {
				return fmt.Errorf("--cluster-id and --node are required")
			}
			rc, err := resolveClusterManifest(cmd)
			if err != nil {
				return err
			}
			defer rc.Cleanup()
			src, cleanup, err := openEdgeRolloutSource(cmd, rc)
			if err != nil {
				return err
			}
			defer cleanup()
			return runEdgeRolloutRetry(cmd.Context(), cmd.OutOrStdout(), liveEdgeRetrier{liveEdgeRolloutSource: src, clusterID: clusterID}, clusterID, nodeID, note)
		},
	}
	cmd.Flags().StringVar(&clusterID, "cluster-id", "", "the edge's cluster")
	cmd.Flags().StringVar(&nodeID, "node", "", "the edge node ID")
	cmd.Flags().StringVar(&note, "note", "", "why the update is retried; saved with the retry")
	return cmd
}
